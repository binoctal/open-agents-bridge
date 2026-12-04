package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Task 7.2. Spec delegation-workspace scenario "装依赖失败就如实报告": the
// configured command runs inside the workspace, with the environment a
// toolchain needs, and what it printed comes back whether it worked or not.
func TestInstallDepsRunsTheConfiguredCommandInTheWorkspace(t *testing.T) {
	tree, _ := newWorkspace(t)
	cwd := filepath.Join(t.TempDir(), "cwd")
	// The stub reports where it ran, what it was given and what it inherited,
	// and leaves a file behind the way an installer does.
	script := stubScript(t, "pwd > '"+cwd+"'\n"+
		"echo \"args: $# $1 $2\"\n"+
		"echo on stdout\n"+
		"echo on stderr >&2\n"+
		"echo \"marker: $DELEGATION_TEST_MARKER\"\n"+
		"mkdir -p node_modules\n"+
		"echo done > node_modules/.installed\n")
	t.Setenv("DELEGATION_TEST_MARKER", "inherited")

	out, err := InstallDeps(context.Background(), tree, script+" one \"two words\"")
	if err != nil {
		t.Fatalf("InstallDeps: %v", err)
	}
	if ranIn := strings.TrimSpace(readFile(t, cwd)); samePath(ranIn) != samePath(tree.Path) {
		t.Errorf("the command ran in %s, want the workspace %s", ranIn, tree.Path)
	}
	if want := "args: 2 one two words\non stdout\non stderr\nmarker: inherited\n"; out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
	// Spec scenario "依赖装好": what the installer left behind is ignored
	// files, so there is still nothing to commit.
	if got := readFile(t, filepath.Join(tree.Path, "node_modules", ".installed")); got != "done\n" {
		t.Errorf("the installer's file is missing (got %q)", got)
	}
	if got := gitIn(t, tree.Path, "status", "--porcelain"); got != "" {
		t.Errorf("git status of the workspace is not clean after the install:\n%s", got)
	}
}

// trackedIgnoreRules is the content of every version-controlled ignore file.
func trackedIgnoreRules(t *testing.T, dir string) map[string]string {
	t.Helper()
	rules := map[string]string{}
	for _, path := range strings.Split(gitLine(t, dir, "ls-files"), "\n") {
		if filepath.Base(path) == ".gitignore" {
			rules[path] = readFile(t, filepath.Join(dir, path))
		}
	}
	return rules
}

// A command that fails is reported as failed, with how it ended and what it
// said. Nothing is run in its place.
func TestInstallDepsReportsAFailureWithItsOutput(t *testing.T) {
	tree, repo := newWorkspace(t)
	calls := fakePackageManagers(t)
	script := stubScript(t, "echo installing\necho 'npm ERR! code E404' >&2\nexit 3\n")

	out, err := InstallDeps(context.Background(), tree, script)
	if err == nil {
		t.Fatalf("InstallDeps = %q, want an error", out)
	}
	// Spec scenario "依赖没装好": the workspace is kept, whatever came of the install.
	if !gitListsWorktree(t, repo, tree.Path) {
		t.Errorf("the workspace %s is no longer registered after a failed install", tree.Path)
	}
	if !strings.Contains(err.Error(), strconv.Quote(script)) || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("error = %q, want it to name the command and the exit status", err)
	}
	if want := "installing\nnpm ERR! code E404\n"; out != want {
		t.Errorf("output = %q, want %q", out, want)
	}

	// A command that is not there at all is not a success either.
	out, err = InstallDeps(context.Background(), tree, "no-such-installer-xyz install")
	if err == nil || !strings.Contains(err.Error(), "exit status 127") {
		t.Errorf("error = %v, want it to name exit status 127", err)
	}
	if !strings.Contains(out, "no-such-installer-xyz") {
		t.Errorf("output = %q, want the shell's message about the missing command", out)
	}
	// No package manager was run in its place: there is not even a log.
	if _, err := os.Stat(calls); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a package manager was run although it was not the configured command: %q", readFileOrEmpty(calls))
	}
}

// Only the configured command runs, and no other when it fails; with none
// nothing runs at all.
func TestInstallDepsRunsTheConfiguredCommandAndNoOther(t *testing.T) {
	tree, _ := newWorkspace(t)
	calls := fakePackageManagers(t)

	if _, err := InstallDeps(context.Background(), tree, "   "); err == nil {
		t.Fatal("InstallDeps with no command ran something")
	}
	if _, err := os.Stat(calls); err == nil {
		t.Errorf("without a command %q ran, want nothing", readFile(t, calls))
	}

	if _, err := InstallDeps(context.Background(), tree, "yarn install --frozen-lockfile"); err != nil {
		t.Fatalf("InstallDeps: %v", err)
	}
	if got := readFile(t, calls); got != "yarn install --frozen-lockfile\n" {
		t.Errorf("calls = %q, want yarn's once", got)
	}
}

// The configured command wins; an empty one, or the retired default
// "npm install", goes by the repository's files, and nothing is guessed when
// they say nothing.
func TestResolveInstallCommand(t *testing.T) {
	repo := func(markers ...string) string {
		dir := t.TempDir()
		for _, m := range markers {
			if err := os.WriteFile(filepath.Join(dir, m), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	cases := []struct {
		name, dir, configured, want string
		detected                    bool
	}{
		{"configured", repo("go.mod"), "  make deps ", "make deps", false},
		{"empty, a Go repository", repo("go.mod"), "", "go mod download", true},
		{"the retired default, a Go repository", repo("go.mod"), "npm install", "go mod download", true},
		{"the retired default, a pnpm repository", repo("package.json", "pnpm-lock.yaml"), " npm install ", "pnpm install --frozen-lockfile", true},
		{"the retired default, an npm repository", repo("package.json"), "npm install", "npm install", true},
		{"npm install with flags is the user's own", repo("go.mod"), "npm install --legacy-peer-deps", "npm install --legacy-peer-deps", false},
		{"nothing to go by", repo("README.md"), "", "", false},
		{"the retired default, nothing to go by", repo(), "npm install", "", false},
	}
	for _, c := range cases {
		got, detected := ResolveInstallCommand(c.dir, c.configured)
		if got != c.want || detected != c.detected {
			t.Errorf("%s: got %q (detected %v), want %q (detected %v)", c.name, got, detected, c.want, c.detected)
		}
	}
}

// hangingScript is a command that never returns by itself. It writes the pid
// of a child it started, so a test can check the child was taken too.
func hangingScript(t *testing.T) (script, pidFile string) {
	t.Helper()
	pidFile = filepath.Join(t.TempDir(), "child.pid")
	script = stubScript(t, "sleep 60 &\necho $! > '"+pidFile+"'\necho started\nwait\n")
	return script, pidFile
}

// The limit takes the whole command down, not only the shell in front of it.
func TestInstallDepsStopsACommandThatDoesNotFinish(t *testing.T) {
	tree, _ := newWorkspace(t)
	script, pidFile := hangingScript(t)
	shortenInstallTimeout(t, 500*time.Millisecond)

	out, err := InstallDeps(context.Background(), tree, script)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want one that wraps context.DeadlineExceeded", err)
	}
	for _, want := range []string{strconv.Quote(script), "没有跑完"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to say %q", err, want)
		}
	}
	if out != "started\n" {
		t.Errorf("output = %q, want what the command printed before the limit", out)
	}
	assertGone(t, strings.TrimSpace(readFile(t, pidFile)))
}

// The caller's context can be shorter than the limit: `delegate cancel`
// depends on a canceled round not leaving the installer running.
func TestInstallDepsStopsWhenTheCallerStopsWaiting(t *testing.T) {
	tree, _ := newWorkspace(t)

	ctx, cancel := context.WithCancel(context.Background())
	script, pidFile := hangingScript(t)
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	out, err := InstallDeps(ctx, tree, script)
	cancel()
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "被取消了") {
		t.Errorf("error = %v, want one that wraps context.Canceled and says so", err)
	}
	if out != "started\n" {
		t.Errorf("output = %q, want %q", out, "started\n")
	}
	assertGone(t, strings.TrimSpace(readFile(t, pidFile)))

	script, pidFile = hangingScript(t)
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := InstallDeps(ctx, tree, script); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want the caller's deadline to be reported as one", err)
	}
	assertGone(t, strings.TrimSpace(readFile(t, pidFile)))
}

// Only the end of a long output is kept, and the kept part is whole lines
// that end where the output ended.
func TestInstallDepsKeepsTheTailOfALongOutput(t *testing.T) {
	tree, _ := newWorkspace(t)
	script := stubScript(t, "i=1\nwhile [ $i -le 2000 ]; do\n  echo \"line $i\"\n  i=$((i+1))\ndone\necho LAST LINE\n")
	full := &strings.Builder{}
	for i := 1; i <= 2000; i++ {
		fmt.Fprintf(full, "line %d\n", i)
	}
	full.WriteString("LAST LINE\n")

	out, err := InstallDeps(context.Background(), tree, script)
	if err != nil {
		t.Fatalf("InstallDeps: %v", err)
	}
	notice, rest, ok := strings.Cut(out, "\n")
	parts := regexp.MustCompile(`^\[前面还有 (\d+) 字节的输出已省略\]$`).FindStringSubmatch(notice)
	if !ok || parts == nil {
		t.Fatalf("output starts with %q, want a line saying how much was omitted", notice)
	}
	omitted, err := strconv.Atoi(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(full.String(), rest) {
		t.Errorf("the kept output is not the end of the command's output:\n%s", rest)
	}
	if want := len(full.String()) - len(rest); omitted != want {
		t.Errorf("notice says %d bytes were omitted, want %d", omitted, want)
	}
	if len(rest) > maxInstallTail || omitted == 0 {
		t.Errorf("kept %d bytes and omitted %d, want at most %d kept and something omitted", len(rest), omitted, maxInstallTail)
	}
	for _, line := range strings.Split(strings.TrimSuffix(rest, "\n"), "\n") {
		if !strings.HasPrefix(line, "line ") && line != "LAST LINE" {
			t.Errorf("a line was cut in half: %q", line)
		}
	}
}

// A command that finished well but left something running must neither hold
// the result back nor be reported as a failure.
func TestInstallDepsReturnsWhenTheCommandLeavesSomethingRunning(t *testing.T) {
	tree, _ := newWorkspace(t)
	shortenInstallWaitDelay(t, 200*time.Millisecond)
	script := stubScript(t, "sleep 3 &\necho installed\n")

	out, err := InstallDeps(context.Background(), tree, script)
	if err != nil {
		t.Fatalf("InstallDeps: %v", err)
	}
	if out != "installed\n" {
		t.Errorf("output = %q, want %q", out, "installed\n")
	}
}

func TestInstallDepsRefusesWhatItCannotRun(t *testing.T) {
	tree, _ := newWorkspace(t)
	calls := fakePackageManagers(t)
	ok := stubScript(t, "exit 0\n")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	missing := &Tree{Path: filepath.Join(t.TempDir(), "missing")}

	for _, c := range []struct {
		name    string
		ctx     context.Context
		tree    *Tree
		command string
		want    error
		words   []string
	}{
		{"a command of two lines", context.Background(), tree, "npm install\necho and more", nil, []string{"必须是单行"}},
		{"a context that is done already", canceled, tree, ok, context.Canceled, []string{"没有启动"}},
		{"no workspace at all", context.Background(), nil, ok, nil, []string{"没有委托工作区"}},
		{"a workspace whose directory is gone", context.Background(), missing, ok, nil, []string{"不存在了"}},
	} {
		_, err := InstallDeps(c.ctx, c.tree, c.command)
		if err == nil {
			t.Errorf("%s: InstallDeps did not fail", c.name)
			continue
		}
		if c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s: error = %v, want one that wraps %v", c.name, err, c.want)
		}
		for _, word := range c.words {
			if !strings.Contains(err.Error(), word) {
				t.Errorf("%s: error = %q, want it to say %q", c.name, err, word)
			}
		}
	}
	if _, err := os.Stat(calls); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused InstallDeps started something (log: %q, err=%v)", readFileOrEmpty(calls), err)
	}

	// A nil context is an ordinary one.
	if _, err := InstallDeps(nil, tree, ok); err != nil {
		t.Errorf("InstallDeps with a nil context: %v", err)
	}
}

// fakePackageManagers puts an npm, a yarn and a pnpm that only log their
// arguments in front of PATH, so nothing reaches a real package manager or
// the network. It returns the path of the log.
func fakePackageManagers(t *testing.T) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "calls")
	bin := t.TempDir()
	for _, name := range []string{"npm", "yarn", "pnpm"} {
		path := filepath.Join(bin, name)
		writeFile(t, path, "#!/bin/sh\necho "+name+" \"$@\" >> '"+log+"'\nexit 0\n")
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func readFileOrEmpty(path string) string {
	content, _ := os.ReadFile(path)
	return string(content)
}

// shortenInstallWaitDelay makes the pipe-holding path quick to reach.
func shortenInstallWaitDelay(t *testing.T, limit time.Duration) {
	t.Helper()
	old := installWaitDelay
	installWaitDelay = limit
	t.Cleanup(func() { installWaitDelay = old })
}

// assertGone waits until no live process has the pid: nothing the install
// command started may outlive the call.
func assertGone(t *testing.T, pid string) {
	t.Helper()
	if pid == "" {
		t.Fatal("the command left no pid to check")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("process %s is still running after InstallDeps returned", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// processGone reports whether the pid is dead or only a corpse waiting for
// init to reap it.
func processGone(pid string) bool {
	if stat, err := os.ReadFile("/proc/" + pid + "/stat"); err == nil {
		// "pid (comm) S ..." — the state follows the last ")".
		fields := strings.TrimSpace(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if state, _, ok := strings.Cut(fields, " "); ok && state == "Z" {
			return true
		}
	}
	return exec.Command("sh", "-c", "kill -0 "+pid+" 2>/dev/null").Run() != nil
}

// ADR 0005 addendum: a sibling repository without an install command of its
// own is installed with what its lock file names; the lock wins over the
// manifest, and a repository that says nothing gets nothing.
func TestDetectInstallCommandFollowsTheLockFile(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  string
	}{
		{"pnpm lock beats package.json", []string{"package.json", "pnpm-lock.yaml"}, "pnpm install --frozen-lockfile"},
		{"yarn", []string{"package.json", "yarn.lock"}, "yarn install"},
		{"bun", []string{"bun.lockb"}, "bun install"},
		{"npm lock", []string{"package-lock.json"}, "npm install"},
		{"bare package.json", []string{"package.json"}, "npm install"},
		{"go", []string{"go.mod", "go.sum"}, "go mod download"},
		{"cargo", []string{"Cargo.toml"}, "cargo fetch"},
		{"uv", []string{"pyproject.toml", "uv.lock"}, "uv sync"},
		{"poetry", []string{"pyproject.toml", "poetry.lock"}, "poetry install"},
		{"bundler", []string{"Gemfile", "Gemfile.lock"}, "bundle install"},
		{"requirements.txt alone is left alone", []string{"requirements.txt"}, ""},
		{"nothing", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range c.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := DetectInstallCommand(dir); got != c.want {
				t.Errorf("DetectInstallCommand = %q, want %q", got, c.want)
			}
		})
	}
	// A directory that only has the name of a marker is not one.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "package.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := DetectInstallCommand(dir); got != "" {
		t.Errorf("a directory named package.json gave %q", got)
	}
}
