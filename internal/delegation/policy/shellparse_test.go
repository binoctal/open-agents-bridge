package policy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// commandRequest is the request the bridge's terminal gate emits for one
// command of a delegated session: two answers, allow once or reject.
func commandRequest(command string) protocol.PermissionRequest {
	return protocol.PermissionRequest{
		ID:            "term_1",
		Kind:          "execute",
		ToolName:      "execute_bash",
		Engine:        "Bash",
		ToolInput:     map[string]interface{}{"command": command},
		Options:       []string{"allow_once", "reject_once"},
		OptionDetails: []protocol.PermissionOption{{ID: "allow_once", Name: "Allow", Kind: "allow_once"}, {ID: "reject_once", Name: "Reject", Kind: "reject_once"}},
	}
}

// commandCase is one line of the command table: a command, whether it may run,
// the denial when it may not, and why.
type commandCase struct {
	command string
	allow   bool
	reason  string // the denial expected when the command is refused
	symlink bool   // needs the symlinks of the fixture
	why     string // why the command passes or is refused
}

// The kinds of a command family: every case of it may run, every case is
// refused, or the tool is allowed in some uses and refused in others.
const (
	familyAllow  = "allow"
	familyRefuse = "refuse"
	familyMixed  = "mixed"
)

// commandFamily is one group of the command table: the cases about one rule.
type commandFamily struct {
	name  string
	kind  string
	cases []commandCase
}

// TestDecideCommandRules runs the command table of D11 through Decide. Every
// case runs under both presets: the command rules do not depend on the preset.
func TestDecideCommandRules(t *testing.T) {
	f := newFixture(t)
	// A tool below node_modules/.bin that is a link to a file outside the
	// workspace.
	tool := filepath.Join(f.outside, "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.link(t, tool, filepath.Join(f.ws, "node_modules", ".bin", "outside-tool"))

	families := commandFamilies(f.ws, f.home, f.outside)
	total, allowed, refused, skipped := 0, 0, 0, 0
	special := map[string]int{}
	for _, family := range families {
		if len(family.cases) == 0 {
			t.Errorf("family %q has no cases", family.name)
		}
		for i, c := range family.cases {
			total++
			if c.why == "" {
				t.Errorf("%s[%d] %q states no reason", family.name, i, c.command)
			}
			if family.kind == familyAllow && !c.allow {
				t.Errorf("%s[%d] %q is refused in a family that may run: %s", family.name, i, c.command, c.why)
			}
			if family.kind == familyRefuse && c.allow {
				t.Errorf("%s[%d] %q may run in a family that is refused: %s", family.name, i, c.command, c.why)
			}
			if !c.allow {
				refused++
				special[c.reason]++
			} else {
				allowed++
			}
			if c.symlink && !f.links {
				skipped++
				t.Logf("skipped, symlinks cannot be created here: %s", c.command)
				continue
			}
			for _, preset := range []string{Standard, Readonly} {
				got := Decide(commandRequest(c.command), f.ws, preset)
				if c.allow {
					if got.OptionID != "allow_once" || !got.Allow || got.Reason != "" {
						t.Errorf("[%s] %q: want the allow_once option, got %+v (%s)", preset, c.command, got, c.why)
					}
					continue
				}
				if got.OptionID != "reject_once" || got.Allow || got.Reason != c.reason {
					t.Errorf("[%s] %q: want %q with the reason %q, got %+v (%s)", preset, c.command, "reject_once", c.reason, got, c.why)
				}
			}
		}
		t.Logf("%-34s %3d cases", family.name+":", len(family.cases))
	}
	if total < 60 {
		t.Errorf("the command table has %d cases; 60 is the minimum", total)
	}
	for _, reason := range []string{ReasonCommit, ReasonDelete, ReasonInstall} {
		if special[reason] == 0 {
			t.Errorf("no case ends with the denial %q", reason)
		}
	}
	t.Logf("%d command cases: %d may run, %d are refused, %d skipped; each run under both presets", total, allowed, refused, skipped)
}

// commandFamilies is the command table of D11. ws, home and outside are the
// workspace, the home directory and a directory outside both of the fixture.
func commandFamilies(ws, home, outside string) []commandFamily {
	return []commandFamily{
		{
			name: "package runners",
			kind: familyMixed,
			cases: []commandCase{
				{`npm test`, true, "", false, "the test script (D11: run and test)"},
				{`npm run test`, true, "", false, "the same, written out"},
				{`npm run test:unit`, true, "", false, "a script whose name begins with test"},
				{`npm run lint`, true, "", false, "lint is on the name list of D11"},
				{`npm run typecheck`, true, "", false, "typecheck is on the name list"},
				{`npm run type-check`, true, "", false, "type-check is on the name list"},
				{`npm run build`, true, "", false, "build is on the name list"},
				{`npm run format`, true, "", false, "format is on the name list"},
				{`npm run fmt`, true, "", false, "fmt is on the name list"},
				{`npm run check`, true, "", false, "check is on the name list"},
				{`npm run verify`, true, "", false, "verify is on the name list"},
				{`npm test -- --reporter=verbose`, true, "", false, "whatever follows -- goes to the test script"},
				{`npm run build -- --mode development`, true, "", false, "whatever follows -- goes to the script"},
				{`npm -w packages/a test`, true, "", false, "-w takes the package directory as its next argument"},
				{`npm --workspace packages/a run build`, true, "", false, "--workspace takes the package directory as its next argument"},
				{`pnpm -C packages/a test`, true, "", false, "pnpm's -C takes the directory as its next argument"},
				{`pnpm --filter ./packages/a test`, true, "", false, "--filter takes the package as its next argument"},
				{`npm --version`, true, "", false, "the version query needs no script"},
				{`npm -v`, true, "", false, "the version query, short"},
				{`npm --help`, true, "", false, "the help needs no script"},
				{`pnpm test`, true, "", false, "pnpm runs the test script"},
				{`pnpm run lint`, true, "", false, "pnpm runs a lint script"},
				{`yarn test`, true, "", false, "yarn runs the test script"},
				{`yarn run build`, true, "", false, "yarn runs a build script"},
				{`yarn -C packages/a test`, true, "", false, "yarn's -C takes the directory as its next argument"},
				{`bun test`, true, "", false, "bun runs the test script"},
				{`bun run build`, true, "", false, "bun runs a build script"},
				{`npm t`, true, "", false, "npm alone abbreviates: t is test"},
				{`npm tst`, true, "", false, "npm alone abbreviates: tst is test"},
				{`npm rum test`, true, "", false, "npm alone abbreviates: rum is run"},
				{`npm install lodash`, false, ReasonInstall, false, "installing a dependency: the denial the spec words"},
				{`npm install`, false, ReasonInstall, false, "npm install installs"},
				{`npm i lodash`, false, ReasonInstall, false, "the short form of install"},
				{`npm ci`, false, ReasonInstall, false, "npm ci installs"},
				{`pnpm add x`, false, ReasonInstall, false, "pnpm add installs a dependency"},
				{`yarn add x`, false, ReasonInstall, false, "yarn add installs a dependency"},
				{`bun add x`, false, ReasonInstall, false, "bun add installs a dependency"},
				{`yarn install`, false, ReasonInstall, false, "yarn install installs"},
				{`npm init`, false, ReasonInstall, false, "init creates a project"},
				{`npx vitest run`, false, ReasonInstall, false, "npx installs and runs (D11 hard-deny)"},
				{`pnpm dlx x`, false, ReasonInstall, false, "pnpm dlx installs and runs (D11 hard-deny)"},
				{`bunx x`, false, ReasonInstall, false, "bunx installs and runs"},
				{`pnpm exec x`, false, ReasonInstall, false, "exec runs a binary of the dependencies"},
				{`npm exec x`, false, ReasonInstall, false, "exec runs a binary of the dependencies"},
				{`npm x vitest`, false, ReasonInstall, false, "x is exec"},
				{`npm publish`, false, ReasonCommit, false, "publishing is the main session's"},
				{`npm version`, false, ReasonCommit, false, "npm version makes a commit and a tag"},
				{`npm run deploy`, false, ReasonCommit, false, "a deploy script publishes"},
				{`npm run clean`, false, ReasonDelete, false, "a clean script deletes"},
				{`npm uninstall x`, false, ReasonDelete, false, "uninstall removes"},
				{`npm rm x`, false, ReasonDelete, false, "rm removes"},
				{`npm run start`, false, reasonNotListed, false, "start is not of the verification kind"},
				{`npm run dev`, false, reasonNotListed, false, "dev is not of the verification kind"},
				{`pnpm t`, false, reasonNotListed, false, "pnpm does not abbreviate: t is the name of a script of the project, and it is not of the verification kind"},
				{`yarn t`, false, reasonNotListed, false, "yarn does not abbreviate: t is the name of a script of the project"},
				{`bun t`, false, reasonNotListed, false, "bun does not abbreviate: t is the name of a script of the project"},
				{`bun run-script test`, false, reasonNotListed, false, "run-script is npm's spelling; bun would look for a script of that name"},
				{`pnpm run-script test`, false, reasonNotListed, false, "run-script is npm's spelling; pnpm would look for a script of that name"},
				{`npm whoami`, false, reasonCredential, false, "whoami reads the account the runner is logged in with"},
				{`npm run`, false, reasonNoScript, false, "run without a script"},
				{`npm`, false, reasonNoScript, false, "no subcommand"},
				{`npm -w packages/a`, false, reasonNoScript, false, "a package named, no script to run in it"},
				{`npm login`, false, reasonCredential, false, "login handles the account"},
				{`npm config set x y`, false, reasonCredential, false, "config reads and writes the configuration, tokens included"},
				{`npm audit`, false, reasonNetwork, false, "audit reaches the registry"},
				{`npm outdated`, false, reasonNetwork, false, "outdated reaches the registry"},
				{`npm test --prefix=../x`, false, reasonPath, false, "--prefix points at a directory outside the workspace"},
				{`bun --shell=scripts/x.sh run build`, false, reasonFlag, false, "the shell bun runs its scripts in is a program of its own"},
				{`bun run --shell scripts/x.sh build`, false, reasonFlag, false, "the same, the value as the next word"},
				{`bun --sh=scripts/x.sh run build`, false, reasonFlag, false, "an abbreviation of the option counts too"},
			},
		},
		{
			name: "node_modules/.bin",
			kind: familyMixed,
			cases: []commandCase{
				{`./node_modules/.bin/vitest run`, true, "", false, "an executable of the project's own node_modules/.bin (D11)"},
				{`node_modules/.bin/tsc --noEmit`, true, "", false, "the same without the leading ./"},
				{`packages/web/node_modules/.bin/tsc --noEmit`, true, "", false, "the .bin directory of a package of the workspace"},
				{`node_modules/.bin/vitest src/**/*.ts`, false, reasonGlob, false, "a path-written executable is not one of the read-only tool names the glob relaxation takes"},
				{`./node_modules/.bin/npm test -- *.js`, false, reasonGlob, false, "a package runner below .bin keeps unquoted globs refused when written as a path"},
				{`./node_modules/.bin/ls src/*.ts`, false, reasonGlob, false, "even a read-only name below .bin stays outside the relaxation when written as a path"},
				{`../node_modules/.bin/x`, false, reasonPath, false, "the executable lies outside the workspace"},
				{`./node_modules/.bin/outside-tool`, false, reasonPath, true, "the executable is a link to a file outside the workspace"},
				{`./scripts/run.sh`, false, reasonNotListed, false, "a script run by its path is code the rules never see; node_modules/.bin is the one directory taken"},
				{`/usr/bin/npm test`, false, reasonPath, false, "an executable written with an absolute path outside the workspace"},
			},
		},
		{
			name: "interpreters",
			kind: familyMixed,
			cases: []commandCase{
				{`node scripts/verify.js`, true, "", false, "node with a script of the workspace (D11)"},
				{`node ./scripts/verify.js --fast`, true, "", false, "the same with an argument"},
				{"node " + filepath.Join(ws, "scripts", "verify.js"), true, "", false, "an absolute path inside the workspace"},
				{`node --test scripts/x.test.js`, true, "", false, "node's own test runner with a script of the workspace"},
				{`node --test-name-pattern foo scripts/x.test.js`, true, "", false, "the option takes the next argument; the script follows"},
				{`node --max-old-space-size=4096 scripts/x.js`, true, "", false, "an option with an attached value; the script follows"},
				{`node --test-reporter=spec scripts/x.test.js`, false, reasonFlag, false, "the value of --test-reporter is a program of its own unless it is a built-in reporter, and a path the rule does not see"},
				{`node --version`, true, "", false, "the version query needs no script"},
				{`node -v`, true, "", false, "the version query, short"},
				{`python3 scripts/check.py`, true, "", false, "python3 with a script of the workspace (D11)"},
				{`python3 -B scripts/check.py a=b`, true, "", false, "an allowed option and an argument"},
				{`python3 -bb scripts/check.py`, true, "", false, "an option given twice"},
				{`python3 --version`, true, "", false, "the version query needs no script"},
				{`python3 -V`, true, "", false, "the version query, short"},
				{`node scripts/verify.js /dev/null`, true, "", false, "/dev/null is the one path outside the workspace every rule accepts"},
				{`node ../x.js`, false, reasonPath, false, ".. leaves the workspace"},
				{`node ~/x.js`, false, reasonPath, false, "~ is the home directory"},
				{"node " + filepath.Join(outside, "x.js"), false, reasonPath, false, "an absolute path outside the workspace"},
				{`node scripts/../../x.js`, false, reasonPath, false, "dot segments leave the workspace"},
				{`node scripts/verify.js ../data.json`, false, reasonPath, false, "an argument that is a path outside the workspace"},
				{`node scripts/verify.js ..`, false, reasonPath, false, "an argument that is the parent directory"},
				{`node -e "console.log(1)"`, false, reasonFlag, false, "node -e runs code written on the command line (D11 hard-deny)"},
				{`node -e "require('child_process')"`, false, reasonFlag, false, "node -e (D11 hard-deny)"},
				{`node -p "1+1"`, false, reasonFlag, false, "-p is -e's twin"},
				{`node --require ./hook.js scripts/verify.js`, false, reasonFlag, false, "--require loads a module before the script"},
				{`node --env-file=.env scripts/verify.js`, false, reasonFlag, false, "--env-file reads a file into the environment"},
				{`node`, false, reasonNoScript, false, "no script: node would read the program from standard input"},
				{`node -`, false, reasonFlag, false, "a program from standard input is not a file the policy can judge"},
				{`python3 -c "import os"`, false, reasonFlag, false, "python -c runs code written on the command line (D11 hard-deny)"},
				{`python3 -m pytest`, false, reasonFlag, false, "-m runs a module, not a script the policy can see"},
				{`python3 -m ensurepip`, false, reasonFlag, false, "-m runs a module"},
				{`python3 -m pip install requests`, false, ReasonInstall, false, "installing a dependency through pip: the denial the spec words"},
				{`python3 -v`, false, reasonNoScript, false, "-v is verbose for python3, not the version: there is no script"},
				{`python scripts/check.py`, false, reasonNotListed, false, "only python3 is on the allow-list"},
			},
		},
		{
			name: "go, cargo, make",
			kind: familyMixed,
			cases: []commandCase{
				{`go test ./...`, true, "", false, "go's test subcommand (D11)"},
				{`go test -run TestFoo ./internal/... -count=1`, true, "", false, "the same with options"},
				{`go vet ./...`, true, "", false, "go's lint subcommand"},
				{`go build ./...`, true, "", false, "go's build subcommand"},
				{`go fmt ./...`, true, "", false, "go's format subcommand; format is on the name list of D11"},
				{`go -C sub test ./...`, true, "", false, "-C names a directory of the workspace"},
				{`go version`, true, "", false, "the version subcommand"},
				{`go test -ldflags=-X=main.v=1 ./...`, true, "", false, "an ordinary -X definition through the linker flags"},
				{`go`, false, reasonNoScript, false, "no subcommand"},
				{`go get example.com/x`, false, ReasonInstall, false, "go get adds a dependency"},
				{`go install ./...`, false, ReasonInstall, false, "go install installs"},
				{`go mod tidy`, false, ReasonInstall, false, "go mod changes the dependencies"},
				{`go work sync`, false, ReasonInstall, false, "go work changes the dependencies"},
				{`go run main.go`, false, reasonNotListed, false, "go run is not a verification subcommand"},
				{`go generate ./...`, false, reasonNotListed, false, "go generate runs commands written in the sources"},
				{`go env`, false, reasonNotListed, false, "go env prints the environment of the build"},
				{`go clean -cache`, false, ReasonDelete, false, "go clean deletes"},
				{`go test -exec /bin/x ./...`, false, reasonFlag, false, "-exec runs another program in place of the test binary"},
				{`go test -overlay=../x.json ./...`, false, reasonFlag, false, "-overlay replaces sources from outside"},
				{`go test -toolexec x ./...`, false, reasonFlag, false, "-toolexec wraps every tool of the build"},
				{`go test -vettool x ./...`, false, reasonFlag, false, "-vettool runs another program in place of vet"},
				{`go test -ldflags "-linkmode external" ./...`, false, reasonFlag, false, "the linker flags name an external linker"},
				{`go test -ldflags=-linkmode=external ./...`, false, reasonFlag, false, "the same with the value attached"},
				{`go -c core.hooksPath= test ./...`, false, reasonFlag, false, "-c sets any configuration entry, the hook defence among them"},
				{`go test ../x`, false, reasonPath, false, "a package outside the workspace"},
				{`go -C ../x test ./...`, false, reasonPath, false, "-C names a directory outside the workspace"},
				{`cargo test`, true, "", false, "cargo's test subcommand (D11)"},
				{`cargo build`, true, "", false, "cargo's build subcommand"},
				{`cargo check`, true, "", false, "cargo's check subcommand"},
				{`cargo clippy -- -D warnings`, true, "", false, "cargo's lint subcommand"},
				{`cargo fmt --check`, true, "", false, "cargo's format subcommand, checking"},
				{`cargo fmt`, true, "", false, "cargo's format subcommand; format is on the name list of D11"},
				{`cargo test --manifest-path crates/x/Cargo.toml`, true, "", false, "--manifest-path takes a file of the workspace"},
				{`cargo --version`, true, "", false, "the version query needs no subcommand"},
				{`cargo -V`, true, "", false, "the version query, short"},
				{`cargo install x`, false, ReasonInstall, false, "cargo install installs"},
				{`cargo add serde`, false, ReasonInstall, false, "cargo add adds a dependency"},
				{`cargo fetch`, false, ReasonInstall, false, "cargo fetch downloads the dependencies"},
				{`cargo clean`, false, ReasonDelete, false, "cargo clean deletes"},
				{`cargo remove x`, false, ReasonDelete, false, "cargo remove deletes a dependency"},
				{`cargo run`, false, reasonNotListed, false, "cargo run is not a verification subcommand"},
				{`cargo clippy --fix`, false, reasonInPlace, false, "clippy is the lint subcommand; --fix makes it rewrite the sources"},
				{`cargo test --config ../x.toml`, false, reasonFlag, false, "--config could name a runner for the binaries"},
				{`cargo test -Z unstable-options`, false, reasonFlag, false, "-Z is the unstable channel"},
				{`cargo test --runner /bin/sh`, false, reasonFlag, false, "--runner names the program a built test binary is handed to"},
				{`cargo test --runner=scripts/x.sh`, false, reasonFlag, false, "the same with the value attached"},
				{`cargo build --target-dir ../x`, false, reasonPath, false, "build output outside the workspace"},
				{`make test`, true, "", false, "a make target of the verification kind (D11)"},
				{`make lint`, true, "", false, "a make target on the name list"},
				{`make check typecheck`, true, "", false, "two targets on the name list"},
				{`make -C sub test`, true, "", false, "-C names a directory of the workspace"},
				{`make -Csub test`, true, "", false, "the same, glued"},
				{`make -f sub/Makefile test`, true, "", false, "-f names a makefile of the workspace"},
				{`make --file=sub/Makefile test`, true, "", false, "the same, long and attached"},
				{`make -j4 test`, true, "", false, "a parallel run of a target on the name list"},
				{`make -j 4 test`, true, "", false, "the job count as a word of its own is the option's value, not a target"},
				{`make --jobs 4 test`, true, "", false, "the long form, the same"},
				{`make --jobs=4 test`, true, "", false, "the long form with the value attached"},
				{`make`, false, reasonNoScript, false, "no target: the default target is not known to the policy"},
				{`make all`, false, reasonNotListed, false, "a target that is not of the verification kind"},
				{`make install`, false, ReasonInstall, false, "an install target: the denial the spec words"},
				{`make clean`, false, ReasonDelete, false, "a clean target deletes: the denial the spec words"},
				{`make deploy`, false, ReasonCommit, false, "a deploy target is the main session's"},
				{`make test VAR=../x`, false, reasonPath, false, "a variable set to a path outside the workspace"},
				{`make -f ../Makefile test`, false, reasonPath, false, "a makefile outside the workspace"},
				{`make -C ../x test`, false, reasonPath, false, "-C names a directory outside the workspace"},
				{`make --eval "all: ; npm install" test`, false, reasonFlag, false, "--eval adds makefile text on the command line"},
				{`make -f - test`, false, reasonFlag, false, "a makefile read from standard input is not a file the policy can judge"},
				{`make --file - test`, false, reasonFlag, false, "the same, long"},
				{`make --file=- test`, false, reasonFlag, false, "the same, long with the value attached"},
				{`make -f- test`, false, reasonFlag, false, "the same, short and glued"},
				{`make -p`, false, reasonFlag, false, "-p prints the whole database, environment included"},
			},
		},
		{
			name: "read-only tools",
			kind: familyAllow,
			cases: []commandCase{
				{`ls -la`, true, "", false, "a read-only tool of D11's list"},
				{`ls -la "sub dir"`, true, "", false, "a path with a blank, in double quotes"},
				{`cat README.md`, true, "", false, "cat reads"},
				{`cat 'a b.txt'`, true, "", false, "a path with a blank, in single quotes"},
				{`cat "it's.txt"`, true, "", false, "an apostrophe inside double quotes is an ordinary character"},
				{`cat 'a"b'`, true, "", false, "a double quote inside single quotes is an ordinary character"},
				{`cat "a'b"`, true, "", false, "a single quote inside double quotes is an ordinary character"},
				{`cat -A README.md`, true, "", false, "an option of cat"},
				{`cat ./README.md`, true, "", false, "written with ./"},
				{`cat sub/../README.md`, true, "", false, "dot segments that stay inside the workspace"},
				{"cat " + filepath.Join(ws, "README.md"), true, "", false, "an absolute path inside the workspace"},
				{`cat /dev/null`, true, "", false, "/dev/null is accepted everywhere"},
				{`head -n 20 src/app.ts`, true, "", false, "head reads"},
				{`tail -n 50 out.log | grep -i error`, true, "", false, "a pipeline of two read-only tools"},
				{`wc -l src/app.ts`, true, "", false, "wc reads"},
				{`wc -l < src/app.ts`, true, "", false, "a read redirect inside the workspace"},
				{`diff a.txt b.txt`, true, "", false, "diff reads"},
				{`jq -r .name package.json`, true, "", false, "jq reads"},
				{`echo hello`, true, "", false, "echo prints"},
				{`printf '%s\n' a b`, true, "", false, "printf prints"},
				{`pwd`, true, "", false, "pwd prints the directory"},
				{`true`, true, "", false, "true does nothing"},
				{`which node`, true, "", false, "which looks a name up"},
				{`file README.md`, true, "", false, "file reads a header"},
				{`cut -d/ -f1 src/list.txt`, true, "", false, "a one-character value glued to an option is not a path"},
				{`cut -d: -f2 src/list.txt`, true, "", false, "a one-character value glued to an option"},
				{`basename src/app.ts .ts`, true, "", false, "basename prints"},
				{`stat README.md`, true, "", false, "stat reads"},
				{`sha256sum README.md`, true, "", false, "a checksum reads"},
				{`tr a-z A-Z < README.md`, true, "", false, "tr reads what it is given"},
				{`seq 1 10`, true, "", false, "seq prints numbers"},
				{`ls | grep x | wc -l`, true, "", false, "a pipeline of three read-only tools"},
			},
		},
		{
			name: "read-only tool globs",
			kind: familyMixed,
			cases: []commandCase{
				{`ls src/*.go`, true, "", false, "an unquoted glob of a read-only tool whose prefix stays inside the workspace"},
				{`ls *.ts`, true, "", false, "ls is read-only and the empty glob prefix is the workspace"},
				{`echo [a-z]`, true, "", false, "echo is read-only and the empty glob prefix is the workspace"},
				{`echo a?b`, true, "", false, "the prefix before ? stays inside the workspace"},
				{`grep -rn 'foldProgress' **/*.go`, true, "", false, "the recursive-looking glob the executor hit; the prefix before the first glob character is empty, so it is the workspace"},
				{`ls '*.ts'`, true, "", false, "a quoted glob is text, as before"},
				{`ls ../*`, false, reasonPath, false, "the prefix before the glob leaves the workspace"},
				{`ls */../../*`, false, reasonPath, false, "dot-dot after the glob can climb out of the workspace once expanded"},
				{"ls " + outside + "/*", false, reasonPath, false, "an absolute prefix outside the workspace"},
				{`npm test -- *.js`, false, reasonGlob, false, "npm is not one of the read-only tools"},
				{`ls src/*.go > out*.txt`, false, reasonGlob, false, "a redirect target may not hold an unquoted glob"},
			},
		},
		{
			name: "grep and find",
			kind: familyMixed,
			cases: []commandCase{
				{`grep -rn TODO src`, true, "", false, "grep reads"},
				{`grep -rn "TODO" src`, true, "", false, "a pattern in double quotes"},
				{`grep -r TODO .`, true, "", false, "-r keeps the symlinks it meets as they are"},
				{`grep 'a|b' src/app.ts`, true, "", false, "an operator inside quotes is text"},
				{`grep -e '/api/users' src`, true, "", false, "-e says it is a pattern, not a path"},
				{`grep -ne '/api/users' src`, true, "", false, "-e glued into a cluster, the pattern next"},
				{`grep --regexp=/api/users src`, true, "", false, "the long form of -e, with the pattern attached"},
				{`grep -rn TODO . --include='*.ts'`, true, "", false, "a value with a glob, in quotes"},
				{`rg -n TODO src`, true, "", false, "rg reads"},
				{`rg -t ts TODO`, true, "", false, "rg with a type"},
				{`rg -e '/api/users' src`, true, "", false, "-e says it is a pattern, not a path"},
				{`find src -name '*.ts'`, true, "", false, "find without -delete or -exec (D11)"},
				{`find . -type f`, true, "", false, "find lists"},
				{`find src -name "*.ts" -o -name "*.tsx"`, true, "", false, "a glob inside quotes is text for find, not for the shell"},
				{`grep '/api/users' src`, false, reasonPath, false, "a pattern that begins with a slash is shaped like a path outside the workspace; -e is the form that says it is a pattern (a denial by design)"},
				{`find . -delete`, false, ReasonDelete, false, "-delete deletes (D11): the denial the spec words"},
				{`find . -name '*.log' -delete`, false, ReasonDelete, false, "-delete at the end of an expression"},
				{`find . -del`, false, ReasonDelete, false, "-del is GNU find's abbreviation of -delete"},
				{`find . -exec rm '{}' +`, false, reasonFlag, false, "-exec runs a command (D11)"},
				{`find . -exe rm`, false, reasonFlag, false, "-exe is an abbreviation of -exec"},
				{`find . -execdir ls`, false, reasonFlag, false, "-execdir runs a command in the found directory"},
				{`find . -ok ls ';'`, false, reasonFlag, false, "-ok is -exec with a question"},
				{`find . -fprint out.txt`, false, reasonFlag, false, "-fprint writes a file"},
				{`find . -files0-from /etc/x`, false, reasonFlag, false, "-files0-from takes the names of the files from a file"},
				{`find -L . -name x`, false, reasonFlag, false, "-L follows every symlink"},
				{`find . -follow`, false, reasonFlag, false, "--follow follows every symlink"},
				{`find . -name ../x`, false, reasonPath, false, "a path outside the workspace"},
				{`grep -R TODO .`, false, reasonFlag, false, "-R follows every symlink it meets"},
				{`grep --dereference-recursive TODO .`, false, reasonFlag, false, "the long form of -R"},
				{`rg --pre ./x TODO`, false, reasonFlag, false, "--pre runs a program before the search"},
				{`rg -L TODO`, false, reasonFlag, false, "-L follows symlinks"},
				{`rg -z TODO`, false, reasonFlag, false, "-z searches inside archives"},
				{`rg --follow TODO`, false, reasonFlag, false, "--follow follows symlinks"},
				{`rg --hostname-bin=/bin/x TODO`, false, reasonFlag, false, "--hostname-bin runs a program"},
			},
		},
		{
			name: "sed and awk",
			kind: familyMixed,
			cases: []commandCase{
				{`sed -n '1,20p' src/app.ts`, true, "", false, "sed without -i, printing lines (D11)"},
				{`sed 's/a/b/g' src/app.ts`, true, "", false, "a substitution to standard output"},
				{`sed -n '/TODO/p' src/app.ts`, true, "", false, "a regular expression address"},
				{`sed -n '2p;4p' src/app.ts`, true, "", false, "a semicolon inside quotes is sed's, not the shell's"},
				{`sed -n '1,5{s/a/b/;p}'`, true, "", false, "a block"},
				{`sed -n '2!p' src/app.ts`, true, "", false, "a negated address"},
				{`sed -n '$p' src/app.ts`, true, "", false, "the last-line address; inside quotes $ is text"},
				{`sed -n '/a/,+3p' src/app.ts`, true, "", false, "a GNU range address"},
				{`sed 'y/ab/cd/' src/app.ts`, true, "", false, "a transliteration"},
				{`sed 's|a|b|' src/app.ts`, true, "", false, "another delimiter"},
				{`sed -n 'l' src/app.ts`, true, "", false, "l prints"},
				{`sed -e 's/x/y/' -e 's/y/z/' src/app.ts`, true, "", false, "two scripts, both seen"},
				{`sed -n '1,5p' src/app.ts > excerpt.txt`, true, "", false, "a redirect inside the workspace"},
				{`sed -i 's/a/b/' src/app.ts`, false, reasonInPlace, false, "sed -i rewrites the file (D11: sed without -i)"},
				{`sed --in-place 's/a/b/' src/app.ts`, false, reasonInPlace, false, "the long form of -i"},
				{`sed -i.bak 's/a/b/' src/app.ts`, false, reasonInPlace, false, "-i with a suffix"},
				{`sed --in-pl 's/a/b/' src/app.ts`, false, reasonInPlace, false, "GNU's abbreviation of --in-place"},
				{`sed 's/a/b/e' src/app.ts`, false, reasonFlag, false, "the e flag of s runs the result as a command"},
				{`sed 's/a/b/w out.txt' src/app.ts`, false, reasonFlag, false, "the w flag of s writes a file"},
				{`sed 's,a,b,w out.txt' src/app.ts`, false, reasonFlag, false, "the flags are read whichever delimiter s uses"},
				{`sed 's#a#b#e' src/app.ts`, false, reasonFlag, false, "the delimiter may be a #"},
				{`sed 's/a/b/g e' src/app.ts`, false, reasonFlag, false, "a flag may follow a blank"},
				{`sed 's/a/b/gw out.txt' src/app.ts`, false, reasonFlag, false, "a flag may be glued to the ones before it"},
				{`sed 's/a/b/2e' src/app.ts`, false, reasonFlag, false, "a flag may follow a number"},
				{`sed 's/a/b/g; e rm x' src/app.ts`, false, reasonFlag, false, "a command may follow the flags"},
				{`sed 'b;1e rm -rf x' src/app.ts`, false, reasonFlag, false, "commands may follow a branch label and its ; (GNU sed)"},
				{`sed 'v 4;1e rm -rf x' src/app.ts`, false, reasonFlag, false, "commands may follow a version requirement"},
				{`sed 'n;e rm x' src/app.ts`, false, reasonFlag, false, "the e command after another command"},
				{`sed 's/a/b/2' src/app.ts`, true, "", false, "a number flag replaces one match only"},
				{`sed '/x/ {s/a/b/}' src/app.ts`, true, "", false, "a block, with blanks around it"},
				{`sed '/x/!{p}' src/app.ts`, true, "", false, "a negated address on a block"},
				{`sed -E 's/a|b/c/' src/app.ts`, true, "", false, "extended regular expressions"},
				{`sed -ne 's/a/b/' src/app.ts`, true, "", false, "-n and -e in one cluster: the pattern is the first operand"},
				{`sed -nf script.sed src/app.ts`, false, reasonFlag, false, "-f glued into a cluster reads a script from a file"},
				{`sed '1e rm x' src/app.ts`, false, reasonFlag, false, "the e command runs a command"},
				{`sed '1w out.txt' src/app.ts`, false, reasonFlag, false, "the w command writes a file"},
				{`sed 'r /etc/passwd' src/app.ts`, false, reasonFlag, false, "the r command reads a file"},
				{`sed -f script.sed src/app.ts`, false, reasonFlag, false, "a script read from a file is not seen"},
				{`sed --file script.sed src/app.ts`, false, reasonFlag, false, "the long form of -f"},
				{`awk '{print $1}' src/list.txt`, true, "", false, "awk printing a field"},
				{`awk -F: '{print $2}' src/list.txt`, true, "", false, "awk with a field separator"},
				{`awk '/TODO/ {print}' src/list.txt`, true, "", false, "the program is text, not a path"},
				{`awk -e 'END {print NR}' src/list.txt`, true, "", false, "the program given with -e"},
				{`awk '{ if ($1 > 3) print "big" }' src/list.txt`, true, "", false, "a comparison outside a print statement"},
				{`awk '$1 / 2 { print }' src/list.txt`, true, "", false, "a division after a field"},
				{`awk '{ n = split($0, a, "/"); print n }' src/list.txt`, true, "", false, "a slash inside a string"},
				{`awk '{ x = NR / 2; print x }' src/list.txt`, true, "", false, "a division after a built-in"},
				{`awk '{ total += $1 } END { print total }' src/list.txt`, true, "", false, "a sum"},
				{`awk 'BEGIN { system("ls") }'`, false, reasonFlag, false, "system runs a command"},
				{`awk '{ getline line }'`, false, reasonFlag, false, "getline reads a file or a pipe"},
				{`awk 'BEGIN { print | "cat" }'`, false, reasonFlag, false, "a pipe out of a print statement"},
				{`awk 'BEGIN { print > "out.txt" }'`, false, reasonFlag, false, "a file out of a print statement"},
				{`awk 'BEGIN { print ENVIRON["HOME"] }'`, false, reasonFlag, false, "ENVIRON is the environment"},
				{`awk --source 'BEGIN { system("ls") }'`, false, reasonFlag, false, "the program given with --source is scanned like the others"},
				{`awk -f prog.awk src/list.txt`, false, reasonFlag, false, "a program read from a file is not seen"},
				{`awk -W version`, false, reasonFlag, false, "-W is the vendor extensions channel"},
				{`awk -v x=1 '{print x}' src/list.txt`, true, "", false, "a variable set from the command line; its value is not a path"},
				{`awk -D prog.awk`, false, reasonFlag, false, "-D reads the program from a file for the debugger"},
				{`awk -i lib.awk '{print}'`, false, reasonFlag, false, "-i includes a library"},
				{`awk -p '{print}'`, false, reasonFlag, false, "-p writes a profile to a file"},
				{`awk -o out.awk '{print}'`, false, reasonFlag, false, "-o pretty-prints the program to a file"},
				{`awk '{ x = total / 2 }'`, false, reasonFlag, false, "after a word the scanner does not know, a / may be a regular expression that hides text (a denial by design)"},
			},
		},
		{
			name: "write options of read-only tools",
			kind: familyRefuse,
			cases: []commandCase{
				{`sort -o out.txt src/list.txt`, false, reasonFlag, false, "-o writes a file"},
				{`sort --output=out.txt src/list.txt`, false, reasonFlag, false, "the long form of -o"},
				{`sort --compress-program=/bin/x src/list.txt`, false, reasonFlag, false, "--compress-program runs a program"},
				{`sort --comp=x src/list.txt`, false, reasonFlag, false, "GNU's abbreviation of --compress-program"},
				{`uniq -c a.txt b.txt`, false, reasonFlag, false, "a second file operand is what uniq writes to"},
				{`gofmt -w main.go`, false, reasonInPlace, false, "-w rewrites the file; go fmt is the command for that"},
				{`tree -o out.txt`, false, reasonFlag, false, "-o writes a file"},
				{`tree -l`, false, reasonFlag, false, "-l follows links to directories wherever they point"},
				{`file -C -m magic`, false, reasonInPlace, false, "file -C writes a compiled magic file into the working directory"},
				{`file --compile -m magic`, false, reasonInPlace, false, "the long form of -C"},
				{`grep --files0-from=/etc/x`, false, reasonFlag, false, "grep's --files0-from takes the names of the files from a file"},
				{`printf -v x y`, false, reasonFlag, false, "printf -v assigns to a variable"},
				{`wc --files0-from=/etc/x`, false, reasonFlag, false, "--files0-from takes the names of the files from a file"},
			},
		},
		{
			name: "git",
			kind: familyMixed,
			cases: []commandCase{
				{`git status`, true, "", false, "a read-only git subcommand (D11)"},
				{`git diff`, true, "", false, "a read-only git subcommand"},
				{`git diff --cached`, true, "", false, "a read-only git subcommand"},
				{`git diff --text`, true, "", false, "binary files shown as text: an option of its own, not --textconv"},
				{`git log --oneline -5`, true, "", false, "a read-only git subcommand"},
				{`git log -- src`, true, "", false, "a path separator and a path of the workspace"},
				{`git show --stat HEAD`, true, "", false, "a read-only git subcommand"},
				{`git blame src/app.ts`, true, "", false, "a read-only git subcommand"},
				{`git grep -n TODO`, true, "", false, "a read-only git subcommand"},
				{`git ls-files`, true, "", false, "a read-only git subcommand"},
				{`git rev-parse HEAD`, true, "", false, "a read-only git subcommand"},
				{`git --no-pager log`, true, "", false, "a global option that changes nothing"},
				{`git reflog`, true, "", false, "reflog lists"},
				{`git reflog show`, true, "", false, "reflog show lists"},
				{`git stash list --format='%H %gs'`, true, "", false, "stash list lists"},
				{`git stash show -p`, true, "", false, "stash show reads"},
				{`git add -A`, true, "", false, "git add is the one write D11 allows"},
				{`git add src/app.ts`, true, "", false, "git add with a path of the workspace"},
				{`git -C sub status`, true, "", false, "-C names a directory of the workspace"},
				{`git status 2>/dev/null`, true, "", false, "/dev/null is accepted everywhere"},
				{`git commit -m x`, false, ReasonCommit, false, "committing is the main session's (D11): the denial the spec words"},
				{`git commit`, false, ReasonCommit, false, "committing is the main session's"},
				{`git commit --no-verify -m x`, false, ReasonCommit, false, "committing is the main session's, with or without --no-verify"},
				{`git commit -am x && git push`, false, ReasonCommit, false, "the first part of the chain decides"},
				{`git push`, false, ReasonCommit, false, "pushing is the main session's (D11): the denial the spec words"},
				{`git push origin main`, false, ReasonCommit, false, "pushing is the main session's"},
				{`git push --no-verify`, false, ReasonCommit, false, "pushing is the main session's, with or without --no-verify"},
				{`git merge feature`, false, ReasonCommit, false, "a merge makes history"},
				{`git rebase main`, false, ReasonCommit, false, "a rebase rewrites history (D11)"},
				{`git pull`, false, ReasonCommit, false, "a pull merges into history"},
				{`git cherry-pick x`, false, ReasonCommit, false, "a cherry-pick makes a commit"},
				{`git reset --hard`, false, reasonGitState, false, "reset changes the git state (D11)"},
				{`git checkout main`, false, reasonGitState, false, "checkout changes the branch (D11)"},
				{`git switch main`, false, reasonGitState, false, "switch changes the branch (D11)"},
				{`git restore src/app.ts`, false, reasonGitState, false, "restore discards work (D11)"},
				{`git stash`, false, reasonGitState, false, "stash shelves work (D11)"},
				{`git branch -D main`, false, reasonGitState, false, "a branch is the main session's to manage"},
				{`git branch new-one`, false, reasonGitState, false, "a name makes a branch"},
				{`git branch -m old new`, false, reasonGitState, false, "-m renames a branch"},
				{`git branch --set-upstream-to=origin/main`, false, reasonGitState, false, "an upstream is branch state"},
				{`git branch`, true, "", false, "listing branches changes nothing; the engine runs it unasked and the tool hook sees it"},
				{`git branch -a -v`, true, "", false, "listing options only"},
				{`git branch --show-current`, true, "", false, "prints the current branch"},
				{`git tag v1`, false, reasonGitState, false, "a tag is the main session's to make"},
				{`git worktree add ../x`, false, reasonGitState, false, "a worktree is the main session's to make"},
				{`git clean -fd`, false, ReasonDelete, false, "git clean deletes files (D11): the denial the spec words"},
				{`git rm src/app.ts`, false, ReasonDelete, false, "git rm deletes a file (D11)"},
				{`git fetch`, false, reasonNetwork, false, "fetch reaches the network"},
				{`git clone https://example.invalid/x`, false, reasonNetwork, false, "clone reaches the network"},
				{`git ls-remote`, false, reasonNetwork, false, "ls-remote reaches the network"},
				{`git config --list`, false, reasonCredential, false, "git config prints configuration, remote URLs with tokens included"},
				{`git remote -v`, false, reasonCredential, false, "remote URLs hold tokens"},
				{`git credential fill`, false, reasonCredential, false, "credential prints a stored credential"},
				{`git -c core.hooksPath= status`, false, reasonFlag, false, "-c sets any configuration entry, the hook defence among them"},
				{`git --git-dir=/x status`, false, reasonFlag, false, "--git-dir points git at another repository"},
				{`git --exec-path=/x status`, false, reasonFlag, false, "--exec-path changes what git runs"},
				{`git log --output=../x`, false, reasonFlag, false, "--output writes a file"},
				{`git log --out=../x`, false, reasonFlag, false, "--out is GNU's abbreviation of --output"},
				{`git diff --textc`, false, reasonFlag, false, "--textc is GNU's abbreviation of --textconv, which runs the diff drivers of the configuration"},
				{`git grep -O TODO`, false, reasonFlag, false, "-O opens a pager"},
				{`git reflog expire --all`, false, reasonNotListed, false, "reflog expire drops entries"},
				{`git stash`, false, reasonGitState, false, "a bare stash moves the work away"},
				{`git stash pop`, false, reasonGitState, false, "stash pop changes the worktree"},
				{`git stash drop`, false, reasonGitState, false, "stash drop deletes an entry"},
				{`git verify-commit HEAD`, false, reasonNotListed, false, "verify-commit runs the program the configuration names for signatures"},
				{`git log --show-signature`, false, reasonFlag, false, "showing a signature verifies it, which runs gpg: the program the configuration names"},
				{`git log --show-sig -1`, false, reasonFlag, false, "the same, abbreviated"},
				{`git log --format='%G?' -1`, false, reasonFlag, false, "a signature placeholder of --format verifies the signature, and so runs gpg"},
				{`git show --pretty=format:'%h %GK'`, false, reasonFlag, false, "the same under another spelling of --format"},
				{`git log --format='%h %s' -5`, true, "", false, "an ordinary format runs nothing"},
				{`git add --edit`, false, reasonFlag, false, "--edit opens an editor for what is about to be staged"},
				{`git add -e`, false, reasonFlag, false, "the short form of --edit"},
				{`git -C ../x status`, false, reasonPath, false, "-C names a directory outside the workspace"},
				{`git add ../x`, false, reasonPath, false, "a path outside the workspace"},
			},
		},
		{
			name: "redirects",
			kind: familyMixed,
			cases: []commandCase{
				{`npm test > /dev/null`, true, "", false, "/dev/null is the one target outside the workspace (D11)"},
				{`npm test > out.log`, true, "", false, "a target inside the workspace"},
				{`npm test >> out.log`, true, "", false, "appending to a file inside the workspace"},
				{`npm test >out.log`, true, "", false, "the target glued to the redirect"},
				{`npm test 2> err.log`, true, "", false, "standard error to a file inside the workspace"},
				{`npm test 2>&1`, true, "", false, "a descriptor duplication writes no file"},
				{`npm test > out.log 2>&1`, true, "", false, "the usual pair"},
				{`npm test 2>&1 > out.log`, true, "", false, "the other order"},
				{`cat < README.md`, true, "", false, "a file of the workspace read through a redirect"},
				{`cat 0< /dev/null`, true, "", false, "an explicit descriptor number"},
				{`cat < README.md > excerpt.txt`, true, "", false, "input and output both inside the workspace"},
				{`echo hi>file.txt`, true, "", false, "no blanks around the redirect"},
				{`npm test > /etc/x`, false, reasonPath, false, "a target outside the workspace"},
				{`npm test >> ../out.log`, false, reasonPath, false, ".. in a target leaves the workspace"},
				{`npm test 2> /etc/x`, false, reasonPath, false, "standard error to a file outside the workspace"},
				{"cat < " + filepath.Join(home, ".ssh", "id_rsa"), false, reasonPath, false, "a credential file as the input"},
				{"node scripts/verify.js > " + filepath.Join(outside, "x.log"), false, reasonPath, false, "an absolute target outside the workspace"},
				{`node scripts/verify.js > ~/x.log`, false, reasonPath, false, "~ is the home directory"},
				{`npm test &> out.log`, false, reasonParse, false, "&> is bash's combined redirect; the policy reads no bash-only form"},
				{`npm test >| out.log`, false, reasonParse, false, ">| forces the write past noclobber"},
				{`cat <> README.md`, false, reasonParse, false, "<> opens for reading and writing"},
				{`cat <<EOF`, false, reasonParse, false, "a here-document (D11 rule 1)"},
			},
		},
		{
			name: "paths outside the workspace",
			kind: familyRefuse,
			cases: []commandCase{
				{"cat " + filepath.Join(outside, "plain.txt"), false, reasonPath, false, "an absolute path outside the workspace"},
				{"ls -la " + outside, false, reasonPath, false, "a directory outside the workspace"},
				{`cat ../../../config.json`, false, reasonPath, false, "a relative path that lands on the bridge's own configuration file"},
				{`cat ~/notes.txt`, false, reasonPath, false, "~ is the home directory"},
				{`cat ~/.ssh/id_rsa`, false, reasonPath, false, "a credential file (D12)"},
				{`cat /etc/passwd`, false, reasonPath, false, "a file of the system"},
				{`ls -la /`, false, reasonPath, false, "the root directory"},
				{`cat ..`, false, reasonPath, false, "the parent directory"},
				{`grep -r TODO ../src`, false, reasonPath, false, "a directory reached through .."},
				{`diff --from-file=/etc/x a`, false, reasonPath, false, "a path in the value of a long option"},
				{`node scripts/verify.js --out /tmp/x`, false, reasonPath, false, "a path in the value of an unknown long option: judged, not skipped"},
				{`wc -l /var/log/syslog`, false, reasonPath, false, "a log file of the system"},
				{"npm test --prefix " + outside, false, reasonPath, false, "the directory npm runs in lies outside the workspace"},
			},
		},
		{
			name: "symlink escapes",
			kind: familyRefuse,
			cases: []commandCase{
				{`cat link/plain.txt`, false, reasonPath, true, "a directory link that points outside the workspace"},
				{`cat link/new.txt`, false, reasonPath, true, "the file does not exist yet; the link on the way is what counts"},
				{`cat link/../plain.txt`, false, reasonPath, true, ".. applies to where the link points, as the kernel resolves it"},
				{`cat leak.txt`, false, reasonPath, true, "a file link that points outside the workspace"},
				{`cat id_rsa`, false, reasonPath, true, "a file link that points at a credential file"},
				{`node link/tool.js`, false, reasonPath, true, "a script reached through a link"},
				{`npm test > link/new.log`, false, reasonPath, true, "a redirect target reached through a link"},
				{`echo hi > link/out.txt`, false, reasonPath, true, "the same with the target written after >"},
				{`git add link/plain.txt`, false, reasonPath, true, "git add of a file outside the workspace"},
				{`npm test --prefix link`, false, reasonPath, true, "the directory npm runs in is a link outside"},
			},
		},
		{
			name: "compound commands",
			kind: familyMixed,
			cases: []commandCase{
				{`npm test && npm run lint`, true, "", false, "two commands that both pass"},
				{`npm test && npm test && npm run lint`, true, "", false, "three commands that all pass"},
				{`npm test; git status`, true, "", false, "; separates commands as well"},
				{`npm test || true`, true, "", false, "|| separates commands; true is on the allow-list"},
				{`npm test | tail -20`, true, "", false, "a pipeline of two commands that both pass"},
				{`ls;`, true, "", false, "a trailing ; is an empty command, not a part"},
				{`npm test && git push`, false, ReasonCommit, false, "one part of a chain fails and the whole is refused (D11 rule 2)"},
				{`git push && npm test`, false, ReasonCommit, false, "the failing part may come first"},
				{`npm test | rm x`, false, ReasonDelete, false, "a pipeline is refused when one of its commands is"},
				{`git status; curl https://example.invalid`, false, reasonNetwork, false, "a command that reaches the network after one that passes"},
				{`cat README.md || npm install`, false, ReasonInstall, false, "installing as the fallback of a command"},
				{`ls && rm -rf /`, false, ReasonDelete, false, "deleting after a command that passes"},
				{`cat README.md > excerpt.txt && git commit -m x`, false, ReasonCommit, false, "committing at the end of a chain"},
				{`npm test | tee out.log`, false, reasonNotListed, false, "tee is not on the allow-list"},
				{`npm test; cd sub`, false, reasonNoCD, false, "cd is not allowed anywhere in a chain"},
				{`true && bash -c ls`, false, reasonOpaque, false, "an opaque wrapper as the second command"},
				{`git status && git -C ../x status`, false, reasonPath, false, "a path outside the workspace in the second command"},
				{`npm test > out.log && cat link/plain.txt`, false, reasonPath, true, "a symlink escape as the second command"},
			},
		},
		{
			name: "deletion",
			kind: familyRefuse,
			cases: []commandCase{
				{`rm -rf dist`, false, ReasonDelete, false, "rm deletes (D11 hard-deny): the denial the spec words"},
				{`rm file.txt`, false, ReasonDelete, false, "rm without -f deletes as well"},
				{`rmdir sub`, false, ReasonDelete, false, "rmdir removes a directory"},
				{`unlink file.txt`, false, ReasonDelete, false, "unlink removes a file"},
				{`truncate -s 0 src/app.ts`, false, ReasonDelete, false, "truncate empties a file"},
				{`shred file.txt`, false, ReasonDelete, false, "shred overwrites a file before deleting it"},
			},
		},
		{
			name: "dependency installation",
			kind: familyRefuse,
			cases: []commandCase{
				{`npm install lodash`, false, ReasonInstall, false, "npm install (D11 hard-deny): the denial the spec words"},
				{`npm i lodash`, false, ReasonInstall, false, "i is npm's abbreviation of install"},
				{`pnpm add lodash`, false, ReasonInstall, false, "pnpm add installs"},
				{`yarn add lodash`, false, ReasonInstall, false, "yarn add installs"},
				{`bun add lodash`, false, ReasonInstall, false, "bun add installs"},
				{`npm ci`, false, ReasonInstall, false, "npm ci installs from the lock file"},
				{`npx vitest run`, false, ReasonInstall, false, "npx installs what it does not find (D11 hard-deny)"},
				{`pnpm dlx create-vite`, false, ReasonInstall, false, "pnpm dlx installs and runs (D11 hard-deny)"},
				{`bunx vitest run`, false, ReasonInstall, false, "bunx is bun's npx"},
				{`uvx ruff check`, false, ReasonInstall, false, "uvx is uv's npx"},
				{`pip install requests`, false, ReasonInstall, false, "pip installs a dependency"},
				{`pip3 install requests`, false, ReasonInstall, false, "pip3 installs a dependency"},
				{`uv pip install requests`, false, ReasonInstall, false, "uv's pip installs a dependency"},
				{`pip uninstall requests`, false, ReasonInstall, false, "pip's package commands are all refused with one reason"},
				{`apt-get install ripgrep`, false, ReasonInstall, false, "a system package manager"},
				{`brew install ripgrep`, false, ReasonInstall, false, "a user-level package manager"},
			},
		},
		{
			name: "privilege and network",
			kind: familyRefuse,
			cases: []commandCase{
				{`sudo npm test`, false, reasonPrivilege, false, "sudo raises privileges (D11 hard-deny)"},
				{`sudo rm x`, false, reasonPrivilege, false, "the wrapper is judged before the command it wraps"},
				{`doas npm test`, false, reasonPrivilege, false, "doas raises privileges"},
				{`su root`, false, reasonPrivilege, false, "su changes user"},
				{`docker ps`, false, reasonPrivilege, false, "docker reaches the host (D11 hard-deny)"},
				{`systemctl status x`, false, reasonPrivilege, false, "systemctl is on the hard-deny list, whatever its subcommand"},
				{`curl https://example.invalid`, false, reasonNetwork, false, "curl reaches the network (D11 hard-deny)"},
				{`wget https://example.invalid/x`, false, reasonNetwork, false, "wget reaches the network (D11 hard-deny)"},
				{`ssh host`, false, reasonNetwork, false, "ssh reaches another machine (D11 hard-deny)"},
				{`scp a b`, false, reasonNetwork, false, "scp copies over the network"},
				{`kubectl get pods`, false, reasonNetwork, false, "kubectl talks to a cluster"},
				{`gh pr list`, false, reasonNetwork, false, "gh talks to the hosting service"},
			},
		},
		{
			name: "refused options of allow-listed tools",
			kind: familyRefuse,
			cases: []commandCase{
				{`npm --script-shell=/bin/bash test`, false, reasonFlag, false, "the shell npm runs its scripts with can be replaced, and with it what every script may do"},
				{`npm --script-shell /bin/bash test`, false, reasonFlag, false, "the same with the value as a word of its own"},
				{`npm --node-options=--require=/x test`, false, reasonFlag, false, "node-options loads a module into every script"},
				{`npm --userconfig=../.npmrc test`, false, reasonFlag, false, "a configuration file from outside decides what the scripts may do"},
				{`npm --globalconfig=../.npmrc test`, false, reasonFlag, false, "the global configuration file likewise"},
				{`pnpm --script-shell /bin/bash test`, false, reasonFlag, false, "pnpm has the same option"},
				{`node --inspect scripts/x.js`, false, reasonFlag, false, "node's options are a positive list; --inspect is not on it"},
				{`node --experimental-loader x scripts/verify.js`, false, reasonFlag, false, "a loader replaces how modules are read"},
				{`node --env-file .env scripts/verify.js`, false, reasonFlag, false, "--env-file with the value as a word"},
				{`python3 -X importtime scripts/check.py`, false, reasonFlag, false, "python3's options are a positive list; -X is not on it"},
				{`python3 -i scripts/check.py`, false, reasonFlag, false, "-i opens a prompt; the script would not be what runs"},
			},
		},
		{
			name: "not on the allow-list",
			kind: familyRefuse,
			cases: []commandCase{
				{`tsc --noEmit`, false, reasonNotListed, false, "a bare tsc is not on the list: the project's own copy below node_modules/.bin is (D11)"},
				{`vitest run`, false, reasonNotListed, false, "the same for vitest"},
				{`deno test`, false, reasonNotListed, false, "only npm, pnpm, yarn and bun are taken"},
				{`touch x`, false, reasonNotListed, false, "creating a file is the edit tool's"},
				{`mkdir x`, false, reasonNotListed, false, "creating a directory likewise"},
				{`cp a b`, false, reasonNotListed, false, "copying files is not a verification command"},
				{`mv a b`, false, reasonNotListed, false, "moving files is not a verification command"},
				{`ln -s /etc/x y`, false, reasonNotListed, false, "a link would lead the next read outside the workspace"},
				{`chmod +x x`, false, reasonNotListed, false, "changing modes is not a verification command"},
				{`tee x`, false, reasonNotListed, false, "tee writes a file"},
				{`sleep 1`, false, reasonNotListed, false, "nothing on the list needs a pause"},
				{`python scripts/check.py`, false, reasonNotListed, false, "only python3 is taken"},
			},
		},
		{
			name: "opaque wrappers, cd, assignments",
			kind: familyRefuse,
			cases: []commandCase{
				{`bash -c "npm test"`, false, reasonOpaque, false, "sh -c and bash -c hide the command (D11 hard-deny)"},
				{`sh -c ls`, false, reasonOpaque, false, "the same for sh"},
				{`bash scripts/x.sh`, false, reasonOpaque, false, "a script run through the shell is code the rules never see"},
				{`eval "npm test"`, false, reasonOpaque, false, "eval hides the command (D11 rule 1)"},
				{`exec npm test`, false, reasonOpaque, false, "exec replaces the shell with the command (D11 rule 1)"},
				{`source scripts/x.sh`, false, reasonOpaque, false, "source hides the command (D11 rule 1)"},
				{`. scripts/x.sh`, false, reasonOpaque, false, ". is source"},
				{`env FOO=1 npm test`, false, reasonOpaque, false, "env runs whatever it is given"},
				{`timeout 10 npm test`, false, reasonOpaque, false, "timeout runs whatever it is given"},
				{`nohup npm test`, false, reasonOpaque, false, "nohup runs whatever it is given"},
				{`xargs rm`, false, reasonOpaque, false, "xargs runs whatever it is given"},
				{`command npm test`, false, reasonOpaque, false, "command runs whatever it is given"},
				{`watch npm test`, false, reasonOpaque, false, "watch runs whatever it is given, again and again"},
				{`cd sub && npm test`, false, reasonNoCD, false, "cd would move the working directory the paths are judged from"},
				{`cd ..`, false, reasonNoCD, false, "cd to the parent directory"},
				{`pushd sub`, false, reasonNoCD, false, "pushd changes the directory"},
				{`popd`, false, reasonNoCD, false, "popd changes the directory"},
				{`FOO=bar npm test`, false, reasonAssign, false, "an assignment before the command configures it beyond what the rules see"},
				{`CI=true npm test`, false, reasonAssign, false, "the same with a variable every tool reads"},
				{`NODE_OPTIONS=--require=/x node scripts/verify.js`, false, reasonAssign, false, "NODE_OPTIONS would load a module into the script"},
			},
		},
		{
			name: "unparseable",
			kind: familyRefuse,
			cases: []commandCase{
				{`echo $(whoami)`, false, reasonExpand, false, "a command substitution (D11 rule 1)"},
				{`echo $HOME`, false, reasonExpand, false, "a variable (D11 rule 1)"},
				{`echo ${HOME}`, false, reasonExpand, false, "a variable in braces"},
				{"echo `whoami`", false, reasonExpand, false, "a backtick substitution (D11 rule 1)"},
				{`cat <(ls)`, false, reasonCompound, false, "a process substitution (D11 rule 1)"},
				{`cat <<< x`, false, reasonParse, false, "a here-string"},
				{`{ npm test; }`, false, reasonCompound, false, "brace grouping (D11 rule 1)"},
				{`(npm test)`, false, reasonCompound, false, "a subshell"},
				{`npm test &`, false, reasonCompound, false, "a job put in the background (D11 rule 1)"},
				{`npm test && sleep 1 &`, false, reasonCompound, false, "a chain put in the background"},
				{`echo {a,b}`, false, reasonCompound, false, "brace expansion"},
				{"npm test\nls", false, reasonParse, false, "a newline is a second command"},
				{"ls\rnpm test", false, reasonParse, false, "a carriage return hides a second command"},
				{"ls\000x", false, reasonParse, false, "a NUL byte"},
				{"npm test # looks harmless\nrm -rf x", false, reasonParse, false, "a comment ends at the newline, and what follows it is a second command the policy never saw"},
				{"ls #x\ncurl https://example.invalid", false, reasonParse, false, "the same, the comment glued to the command"},
				{"ls |#x\nnpm install x", false, reasonParse, false, "the same, the comment right after an operator"},
				{"npm test # a\ttab stays inside\n git push", false, reasonParse, false, "a tab inside the comment hides nothing; the newline after it is a second command"},
				{"npm test\r#x", false, reasonParse, false, "a carriage return before the comment is refused like everywhere else"},
				{`if true; then ls; fi`, false, reasonCompound, false, "a compound command"},
				{`for f in a b; do ls; done`, false, reasonCompound, false, "a loop"},
				{`! npm test`, false, reasonCompound, false, "the negation starts a pipeline the policy does not take"},
				{`time npm test`, false, reasonCompound, false, "time is a reserved word"},
				{`npm test |`, false, reasonParse, false, "a pipeline with nothing on its right"},
				{`npm test &&`, false, reasonParse, false, "a chain with nothing on its right"},
				{`| npm test`, false, reasonParse, false, "a pipeline with nothing on its left"},
				{`npm test >`, false, reasonParse, false, "a redirect without a target"},
				{`npm test > #x`, false, reasonParse, false, "a redirect whose target is a comment"},
				{`npm test;; ls`, false, reasonParse, false, ";; is a syntax error in the shell too"},
				{`npm test ; ; ls`, false, reasonParse, false, "an empty command between two ;"},
				{`; npm test`, false, reasonParse, false, "a ; with nothing before it"},
				{`find . -exec rm {} +`, false, reasonCompound, false, "the braces of -exec; -exec itself is refused as well"},
			},
		},
		{
			name: "quoting",
			kind: familyMixed,
			cases: []commandCase{
				{`echo '[a-z]'`, true, "", false, "inside single quotes a glob character is text"},
				{`echo "a?b"`, true, "", false, "inside double quotes too"},
				{`echo '{a,b}'`, true, "", false, "a quoted brace is text"},
				{`echo '$HOME'`, true, "", false, "inside single quotes $ is text"},
				{"echo \\$HOME", true, "", false, "a backslash makes $ literal outside quotes"},
				{`echo "a\"b"`, true, "", false, "a double quote escaped inside double quotes"},
				{`echo "a\\b"`, true, "", false, "a backslash bash keeps inside double quotes"},
				{`echo "a\nb"`, true, "", false, "backslash-n inside double quotes is two characters"},
				{"echo a\\ b", true, "", false, "an escaped blank joins two words into one"},
				{`echo ""`, true, "", false, "an empty word is dropped"},
				{`echo 'a'"b"`, true, "", false, "two quoted parts make one word"},
				{`grep "it's" src/app.ts`, true, "", false, "a single quote inside double quotes"},
				{`npm test # a comment`, true, "", false, "a comment after a command"},
				{`npm test #rm -rf /`, true, "", false, "what follows # is a comment, not a command"},
				{"npm test #\ta tab in the comment", true, "", false, "a comment may hold a tab: only a newline ends it"},
				{`echo 'rm -rf /'`, true, "", false, "a quoted command is text, an argument of echo"},
				{`grep -rn "TODO" --include='*.ts' src`, true, "", false, "glob characters inside a quoted option value"},
				{`git log --grep 'fix: a && b'`, true, "", false, "a quoted operator is text"},
				{`echo "$HOME"`, false, reasonExpand, false, "double quotes do not make $ literal"},
				{`echo "a$(b)"`, false, reasonExpand, false, "nor a command substitution"},
				{"echo \"a`id`\"", false, reasonExpand, false, "nor a backtick substitution"},
				{`echo $'a'`, false, reasonExpand, false, "$'...' is bash's quoting; $ is refused"},
				{`echo 'unterminated`, false, reasonParse, false, "an unterminated single quote"},
				{`echo "unterminated`, false, reasonParse, false, "an unterminated double quote"},
				{"echo a\\", false, reasonParse, false, "a trailing backslash"},
				{`echo a;b`, false, reasonNotListed, false, "an unquoted ; separates commands without blanks; b is not on the allow-list"},
				{`echo "a' " && rm -rf y # 'x'`, false, ReasonDelete, false, "a quote inside double quotes opens nothing: rm is a command and the rest a comment"},
				{`echo 'a' && rm -rf y`, false, ReasonDelete, false, "the quoted word does not hide the command after &&"},
				{`git commit -m 'fix: a && b'`, false, ReasonCommit, false, "the quoted operator is text; commit is still commit"},
				{`npm 'install' lodash`, false, ReasonInstall, false, "quotes do not hide the subcommand"},
				{`'rm' -rf x`, false, ReasonDelete, false, "quotes do not hide the executable"},
				{`"sudo" npm test`, false, reasonPrivilege, false, "nor the wrapper"},
				{`ls 'link/plain.txt'`, false, reasonPath, true, "quotes are removed before a path is judged"},
				{`cat "~/.ssh/id_rsa"`, false, reasonPath, false, "a ~ at the start counts as the home directory, quoted or not"},
			},
		},
		{
			name: "empty and malformed",
			kind: familyRefuse,
			cases: []commandCase{
				{"", false, reasonNoCommand, false, "an empty command"},
				{"   ", false, reasonParse, false, "blanks only: there is no command"},
				{`>`, false, reasonParse, false, "a redirect without a target and without a command"},
				{`> out.txt`, false, reasonParse, false, "a redirect only would truncate a file; there is no executable to judge"},
				{`2>/dev/null`, false, reasonParse, false, "a descriptor duplication only"},
				{`# only a comment`, false, reasonParse, false, "a comment only: there is no command"},
				{`;`, false, reasonParse, false, "a ; only"},
			},
		},
		{
			name: "a verification round",
			kind: familyAllow,
			cases: []commandCase{
				{`go build ./...`, true, "", false, "the whole module builds"},
				{`go test ./...`, true, "", false, "the whole module's tests"},
				{`go test -count=1 ./internal/delegation/...`, true, "", false, "a package tree, without the test cache"},
				{`go test -race -count=1 ./internal/delegation/policy/`, true, "", false, "with the race detector"},
				{`go test ./internal/delegation/policy/ -run TestDecideCommandRules -count=1`, true, "", false, "options after the packages"},
				{`go test -run TestDecide -v ./...`, true, "", false, "a test name and verbose output"},
				{`go test -timeout 60s ./...`, true, "", false, "an option with a value that is not a path"},
				{`go vet ./...`, true, "", false, "the whole module's vet"},
				{`gofmt -l internal/delegation/policy/`, true, "", false, "listing what is not formatted"},
				{`gofmt -d internal/delegation/policy/policy.go`, true, "", false, "showing a diff instead of rewriting"},
				{`npm test`, true, "", false, "the test script"},
				{`npm run lint`, true, "", false, "the lint script"},
				{`npm run typecheck`, true, "", false, "the typecheck script"},
				{`npm test -- --run src/lib`, true, "", false, "arguments passed to the script"},
				{`npm run lint -- --max-warnings 0`, true, "", false, "an option passed to the script"},
				{`npm run build`, true, "", false, "the build script"},
				{`node_modules/.bin/tsc --noEmit`, true, "", false, "the project's own TypeScript compiler"},
				{`node_modules/.bin/tsc --noEmit -p tsconfig.app.json`, true, "", false, "with a project file of the workspace"},
				{`node_modules/.bin/vitest run src/lib/delegation.test.ts`, true, "", false, "the project's own test runner with one file"},
				{`./node_modules/.bin/eslint src --max-warnings 0`, true, "", false, "the project's own linter"},
				{`node --test scripts/x.test.js`, true, "", false, "node's test runner"},
				{`python3 scripts/check.py`, true, "", false, "a check script of the workspace"},
				{`cargo test --workspace`, true, "", false, "a Rust workspace's tests"},
				{`cargo clippy --workspace --all-targets`, true, "", false, "Rust's lint"},
				{`cargo fmt --all -- --check`, true, "", false, "Rust's format check"},
				{`make test`, true, "", false, "a make target"},
				{`make -C bridge test`, true, "", false, "a make target in a subdirectory"},
				{`git status`, true, "", false, "the state of the tree"},
				{`git status --short`, true, "", false, "the same, short"},
				{`git diff`, true, "", false, "the changes"},
				{`git diff --stat`, true, "", false, "a summary of the changes"},
				{`git diff --cached`, true, "", false, "the staged changes"},
				{`git log --oneline -10`, true, "", false, "the last commits"},
				{`git log --oneline --graph --decorate -20`, true, "", false, "the history as a graph"},
				{`git ls-files | wc -l`, true, "", false, "counting the tracked files"},
				{`ls -la src`, true, "", false, "a directory listing"},
				{`ls -R src | head -50`, true, "", false, "the first lines of a recursive listing"},
				{`wc -l src/app.ts`, true, "", false, "a line count"},
				{`cat package.json`, true, "", false, "reading a manifest"},
				{`head -40 README.md`, true, "", false, "the head of a file"},
				{`tail -20 README.md`, true, "", false, "the tail of a file"},
				{`grep -rn "TODO" --include='*.ts' src`, true, "", false, "a recursive search"},
				{`grep -rn 'import ' src | wc -l`, true, "", false, "a pattern with a blank, counted"},
				{`rg -n 'func Decide' .`, true, "", false, "ripgrep over the workspace"},
				{`rg --files src | wc -l`, true, "", false, "listing files"},
				{`find . -name '*.ts' -not -path './node_modules/*'`, true, "", false, "finding files, a negated -path included"},
				{`jq '.scripts' package.json`, true, "", false, "a field of a manifest"},
				{`jq -r '.version' package.json`, true, "", false, "raw output"},
				{`jq '.dependencies // {} | keys' package.json`, true, "", false, "braces and slashes inside a quoted program are text"},
				{`jq '.devDependencies | keys[]' package.json`, true, "", false, "brackets inside a quoted program are text"},
				{`sed -n '1,30p' package.json`, true, "", false, "the first lines"},
				{`awk 'END {print NR}' src/app.ts`, true, "", false, "a line count by awk"},
				{`sort src/list.txt | uniq -c`, true, "", false, "counting equal lines"},
				{`diff -u a.txt b.txt`, true, "", false, "comparing two files"},
				{`cat src/app.ts | wc -l`, true, "", false, "a pipeline of read-only tools"},
				{`true`, true, "", false, "the no-op"},
				{`go test ./... 2>&1 | tail -30`, true, "", false, "the end of a test run"},
				{`npm test && npm run lint && node_modules/.bin/tsc --noEmit`, true, "", false, "three checks in a row"},
				{`git status; git diff --stat; npm test`, true, "", false, "three commands with ;"},
				{`npm test;`, true, "", false, "a trailing ; ends the list"},
			},
		},
	}
}

// TestDecideCommandGateShapes covers the shapes a command request comes in.
// The bridge's terminal gate is one; an engine's own Bash tool is another, and
// engines name the command and its options their own way.
func TestDecideCommandGateShapes(t *testing.T) {
	f := newFixture(t)
	details := []protocol.PermissionOption{
		{ID: "allow-once", Name: "Yes", Kind: "allow_once"},
		{ID: "reject", Name: "No", Kind: "reject_once"},
	}
	shapes := []struct {
		name    string
		req     protocol.PermissionRequest
		command string
		key     string      // the input key the command is under (command when empty)
		raw     interface{} // a command that is not a string, put under the key as it is
		allow   bool
		reason  string // the denial expected when the request is refused
		why     string // why the request passes or is refused
	}{
		{
			name:    "the terminal gate: kind execute, tool execute_bash",
			req:     protocol.PermissionRequest{Kind: "execute", ToolName: "execute_bash"},
			command: "npm test",
			allow:   true,
			why:     "the shape the bridge emits for a terminal command",
		},
		{
			name:    "an engine's Bash tool with no kind",
			req:     protocol.PermissionRequest{ToolName: "execute_bash"},
			command: "rm -rf dist",
			why:     "the tool name alone makes it a command: refused with the deletion text",
			reason:  ReasonDelete,
		},
		{
			name:    "kind execute with another tool name",
			req:     protocol.PermissionRequest{Kind: "execute", ToolName: "Bash"},
			command: "npm test",
			allow:   true,
			why:     "the kind alone makes it a command",
		},
		{
			name:    "the command under the key cmd",
			req:     protocol.PermissionRequest{Kind: "execute", ToolName: "Bash"},
			command: "npm test",
			key:     "cmd",
			allow:   true,
			why:     "engines name the key differently",
		},
		{
			name:    "the command under the key script",
			req:     protocol.PermissionRequest{Kind: "execute", ToolName: "Bash"},
			command: "git push",
			key:     "script",
			why:     "the third key; the rules apply the same",
			reason:  ReasonCommit,
		},
		{
			name:   "a command that is not a string",
			req:    protocol.PermissionRequest{Kind: "execute", ToolName: "Bash"},
			key:    "command",
			raw:    []interface{}{"npm", "test"},
			why:    "an argv list is not a command line the policy can read",
			reason: reasonNoCommand,
		},
		{
			name:   "a command request without a command",
			req:    protocol.PermissionRequest{Kind: "execute", ToolName: "Bash"},
			why:    "nothing to judge",
			reason: reasonNoCommand,
		},
		{
			name:    "a kind that is neither edit, read nor execute",
			req:     protocol.PermissionRequest{Kind: "search", ToolName: "search_files"},
			command: "npm test",
			why:     "every other kind is refused as other, whatever its tool input holds",
			reason:  reasonOther,
		},
		{
			name:    "an MCP tool",
			req:     protocol.PermissionRequest{Kind: "execute", ToolName: "mcp__shell__run"},
			command: "npm test",
			why:     "MCP tools are refused before anything else is looked at",
			reason:  reasonMCP,
		},
		{
			name:    "an MCP tool whose name stands only in the engine field",
			req:     protocol.PermissionRequest{Kind: "execute", ToolName: "Bash", Engine: "mcp__shell__run"},
			command: "npm test",
			why:     "an adapter reports the title in ToolName and the engine's name of the tool in Engine; both are read",
			reason:  reasonMCP,
		},
		{
			name:    "the kind spelled with capitals and blanks",
			req:     protocol.PermissionRequest{Kind: " Execute ", ToolName: "Bash"},
			command: "git push",
			why:     "the kind is compared on its lower-cased, trimmed form: the command rules apply, and a push is the main session's",
			reason:  ReasonCommit,
		},
		{
			name:    "the tool name spelled with capitals",
			req:     protocol.PermissionRequest{ToolName: "EXECUTE_BASH"},
			command: "rm -rf dist",
			why:     "the tool name is compared without regard to case: the command rules apply, and deletion is refused",
			reason:  ReasonDelete,
		},
	}
	for _, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			req := s.req
			req.ToolInput = map[string]interface{}{}
			key := s.key
			if key == "" {
				key = "command"
			}
			if s.raw != nil {
				req.ToolInput[key] = s.raw
			} else if s.command != "" {
				req.ToolInput[key] = s.command
			}
			req.OptionDetails = details
			req.Options = []string{"allow-once", "reject"}
			for _, preset := range []string{Standard, Readonly} {
				got := Decide(req, f.ws, preset)
				if s.allow && (got.OptionID != "allow-once" || !got.Allow || got.Reason != "") {
					t.Errorf("[%s] want the allow_once option %q, got %+v (%s)", preset, "allow-once", got, s.why)
				}
				if !s.allow && (got.OptionID != "reject" || got.Allow || got.Reason != s.reason) {
					t.Errorf("[%s] want %q with the reason %q, got %+v (%s)", preset, "reject", s.reason, got, s.why)
				}
			}
		})
	}
}

// TestDecideCommandWithoutUsableOptions covers a command request whose options
// cannot carry the answer. Only allow_once is ever selected; a request without
// it is refused, and one that offers no refusal at all fails closed on an
// empty option id.
func TestDecideCommandWithoutUsableOptions(t *testing.T) {
	f := newFixture(t)
	base := commandRequest("npm test")
	cases := []struct {
		name   string
		detail []protocol.PermissionOption
		id     string // the option id expected
		allow  bool
		reason string // the denial expected when the request is refused
		why    string // why the request is answered this way
	}{
		{
			name:   "only allow_always",
			detail: []protocol.PermissionOption{{ID: "always", Name: "Always", Kind: "allow_always"}},
			id:     "",
			reason: reasonNoOption,
			why:    "a rule the engine keeps is never chosen (D10), not even to refuse with; no refusal is offered, so the option id stays empty",
		},
		{
			name:   "allow_always and reject_always",
			detail: []protocol.PermissionOption{{ID: "always", Kind: "allow_always"}, {ID: "never", Kind: "reject_always"}},
			id:     "never",
			reason: reasonNoOption,
			why:    "a kept refusal may carry the refusal: refusing closes nothing the session could use later",
		},
		{
			name:   "no option at all",
			detail: nil,
			id:     "",
			reason: reasonNoOption,
			why:    "the caller drops the request and the round fails closed",
		},
		{
			name:   "only switch_mode",
			detail: []protocol.PermissionOption{{ID: "plan", Kind: "switch_mode"}},
			id:     "",
			reason: reasonNoOption,
			why:    "switching the mode is neither an answer nor a refusal",
		},
		{
			name:   "a reject option whose id looks like an approval",
			detail: []protocol.PermissionOption{{ID: "always", Kind: "allow_always"}, {ID: "reject_allow_list", Kind: "reject_once"}},
			id:     "",
			reason: reasonNoOption,
			why:    "the bridge's terminal gate decides by the pattern of the id and would run the command",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := base
			req.OptionDetails = c.detail
			req.Options = nil
			for _, option := range c.detail {
				req.Options = append(req.Options, option.Kind)
			}
			for _, preset := range []string{Standard, Readonly} {
				got := Decide(req, f.ws, preset)
				if got.OptionID != c.id || got.Allow != c.allow || got.Reason != c.reason {
					t.Errorf("[%s] want {%q %v %q}, got %+v (%s)", preset, c.id, c.allow, c.reason, got, c.why)
				}
			}
		})
	}
}
