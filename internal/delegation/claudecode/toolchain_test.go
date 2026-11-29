package claudecode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// toolchainDir is a PATH directory with a git that does nothing and a node that
// prints nodeVersion; script replaces the body of node when a version print is
// not enough, and both empty leave node out.
func toolchainDir(t *testing.T, nodeVersion, script string) string {
	t.Helper()
	dir := t.TempDir()
	if nodeVersion != "" {
		script = "printf '%s\\n' '" + nodeVersion + "'\n"
	}
	if script != "" {
		writeTool(t, filepath.Join(dir, "node"), "#!/bin/sh\n"+script)
	}
	writeTool(t, filepath.Join(dir, "git"), "#!/bin/sh\nexit 0\n")
	return dir
}

func writeTool(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeManifest(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "package.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Spec delegation-local-entry scenario "工具链齐全": nothing is said.
func TestToolchainIsComplete(t *testing.T) {
	e := New()
	if issue := e.ToolchainIssue(toolchainDir(t, "v22.3.1", "")); issue != "" {
		t.Fatalf("complete toolchain reported a problem: %s", issue)
	}
}

// Spec delegation-local-entry scenario "工具链不全": not ready, what is
// missing, and where to start the bridge again.
func TestToolchainReportsWhatIsMissing(t *testing.T) {
	cases := []struct {
		name, node, script, want string
	}{
		{"no node", "", "", "PATH 里找不到 node"},
		{"node too old", "v18.19.1", "", "是 v18.19，委托会话需要 Node.js 20.10"},
		{"node too old by a patch version", "v20.9.9", "", "需要 Node.js 20.10"},
		{"node prints nothing", "", "exit 0\n", "node 报的版本读不出来"},
		{"node prints something else", "not-a-version", "", "node 报的版本读不出来（not-a-version）"},
		{"node does not run", "", "exit 3\n", "运行不起来（退出码 3）"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := New(WithAdapterManifest(writeManifest(t, `{"engines":{"node":">=20.10.0"}}`)))
			issue := e.ToolchainIssue(toolchainDir(t, c.node, c.script))
			if !strings.HasSuffix(issue, ToolchainHint) {
				t.Fatalf("the message does not say what to do: %q", issue)
			}
			if !strings.Contains(issue, c.want) {
				t.Fatalf("message %q does not say %q", issue, c.want)
			}
		})
	}

	e := New()
	dir := toolchainDir(t, "v22.3.1", "")
	if err := os.Remove(filepath.Join(dir, "git")); err != nil {
		t.Fatal(err)
	}
	if issue := e.ToolchainIssue(dir); !strings.Contains(issue, "PATH 里找不到 git") {
		t.Fatalf("a missing git was not reported: %q", issue)
	}
}

// The floor comes from the adapter's own manifest; the fixed one is for a
// manifest that is not there.
func TestToolchainReadsTheFloorFromTheAdapterManifest(t *testing.T) {
	e := New(WithAdapterManifest(writeManifest(t, `{"name":"adapter","version":"1.0.0","engines":{"node":">=20.10.0"}}`)))
	if issue := e.ToolchainIssue(toolchainDir(t, "v20.10.1", "")); issue != "" {
		t.Fatalf("v20.10.1 meets >=20.10.0: %q", issue)
	}
	if issue := e.ToolchainIssue(toolchainDir(t, "v20.9.9", "")); issue == "" {
		t.Fatal("v20.9.9 is below >=20.10.0")
	}

	fallback := New(WithAdapterManifest(filepath.Join(t.TempDir(), "missing.json")))
	if issue := fallback.ToolchainIssue(toolchainDir(t, "v20.11.0", "")); issue == "" {
		t.Fatalf("without a manifest the floor is Node.js %s", FallbackMinNode)
	}
	if issue := fallback.ToolchainIssue(toolchainDir(t, "v"+FallbackMinNode+".0.0", "")); issue != "" {
		t.Fatalf("the fixed floor was not used: %q", issue)
	}
}

// node is asked for its version with a PATH and a home alone: nothing of the
// bridge's own environment reaches it. The stand-in node reports v22 when its
// environment holds no identity variable, and a version from another century
// when it does.
func TestToolchainRunsNodeWithABareEnvironment(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "k-not-for-node")
	script := "if env | cut -d= -f1 | grep -qx 'ANTHROPIC_API_KEY'; then printf 'v0\\n'; else printf 'v22\\n'; fi\n"
	if issue := New().ToolchainIssue(toolchainDir(t, "", script)); issue != "" {
		t.Fatalf("node was started with the bridge's environment: %q", issue)
	}
}

func TestNodeFloor(t *testing.T) {
	cases := []struct {
		spec         string
		major, minor int
		ok           bool
	}{
		{">=22", 22, 0, true},
		{">=20.10.0", 20, 10, true},
		{">=20.10.0 <23", 20, 10, true},
		{"^22.1.0", 22, 1, true},
		{"~22", 22, 0, true},
		{"22.12.0", 22, 12, true},
		{"=22", 22, 0, true},
		{"", 0, 0, false},
		{"*", 0, 0, false},
		{"<23", 0, 0, false},
		{">20", 0, 0, false},
	}
	for _, c := range cases {
		major, minor, ok := nodeFloor(c.spec)
		if major != c.major || minor != c.minor || ok != c.ok {
			t.Errorf("nodeFloor(%q) = %d, %d, %v; want %d, %d, %v", c.spec, major, minor, ok, c.major, c.minor, c.ok)
		}
	}
}
