package policy

// The allow-list of D11 rule 2: which executables a delegated session may run
// and what is checked on their arguments. The list is positive on purpose:
// an executable that is not here is refused, and the main session extends the
// list when a legitimate command is missing from it (reason: "命令不在允许
// 清单里").
//
// The list is a guardrail against the direct forms of what the session must
// not do — not a sandbox. `node script.js`, an npm script or a make target is
// code the session wrote itself; the policy cannot see into it.

import (
	"path/filepath"
	"strings"
)

// toolRule judges the arguments of one allow-listed executable. It returns ""
// when they may run and the denial text otherwise. A tool with a rule of its
// own ends by applying the path rule too, because it holds for every argument.
type toolRule func(rc *ruleContext, args []string) string

// readOnlyTools are the executables that only read and print.
var readOnlyTools = []string{
	"ls", "cat", "head", "tail", "wc", "grep", "rg", "find", "diff", "jq", "awk", "sed",
	"sort", "uniq", "echo", "printf", "pwd", "true", "false", "test", "which", "file",
	"stat", "du", "tree", "basename", "dirname", "cut", "tr", "nl", "cmp", "comm",
	"paste", "strings", "seq", "od", "realpath", "readlink", "id",
	"uname", "sha256sum", "sha1sum", "sha512sum", "md5sum", "b2sum", "cksum", "gofmt",
}

// readOnlyToolNames is the same list as a lookup table. The glob exception in
// judgeSimple is tied to this list, not merely to having any tool rule.
var readOnlyToolNames = set(readOnlyTools...)

// toolRules maps an executable to the rule for its arguments.
var toolRules = func() map[string]toolRule {
	m := map[string]toolRule{}
	for _, name := range readOnlyTools {
		m[name] = judgeReadonlyTool
	}
	m["sort"] = judgeSort
	m["uniq"] = judgeUniq
	m["printf"] = judgePrintf
	m["tree"] = judgeTree
	m["file"] = judgeFile
	m["gofmt"] = judgeGofmt
	m["rg"] = judgeRg
	m["grep"] = judgeGrep
	m["find"] = judgeFind
	m["sed"] = judgeSed
	m["awk"] = judgeAwk
	m["jq"] = judgeJq
	m["test"] = judgeTest
	m["tail"] = judgeTail
	for _, name := range []string{"sha256sum", "sha1sum", "sha512sum", "md5sum", "b2sum", "cksum"} {
		m[name] = judgeChecksum
	}
	// Build, test and format tools. Each package runner gets the rule made
	// for it: the aliases of their subcommands differ.
	m["npm"], m["pnpm"], m["yarn"], m["bun"] = judgePackageRunner("npm"), judgePackageRunner("pnpm"), judgePackageRunner("yarn"), judgePackageRunner("bun")
	m["node"] = judgeNode
	m["python3"] = judgePython
	m["go"] = judgeGo
	m["cargo"] = judgeCargo
	m["make"] = judgeMake
	m["git"] = judgeGit
	return m
}()

// set makes a lookup table out of names.
func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// optionName splits an option into its name without dashes and its attached
// value: --name, --name=value, -n, -n=value.
func optionName(a string) (name, value string, hasValue bool) {
	name = strings.TrimLeft(a, "-")
	if i := strings.IndexByte(name, '='); i >= 0 {
		return name[:i], name[i+1:], true
	}
	return name, "", false
}

// shortCluster returns what follows the dash of a short option (-n, -np,
// -n=value), "" for anything else.
func shortCluster(a string) string {
	if len(a) < 2 || a[0] != '-' || a[1] == '-' {
		return ""
	}
	return a[1:]
}

// splitFlag splits an option into its name and its attached value. The name
// ends at = or at a blank: a value that was quoted holds blanks now
// (-ldflags "-linkmode external").
func splitFlag(a string) (name, value string, attached bool) {
	rest := strings.TrimLeft(a, "-")
	if i := strings.IndexAny(rest, "= \t"); i >= 0 {
		if rest[i] == '=' {
			return rest[:i], rest[i+1:], true
		}
		return rest[:i], "", false
	}
	return rest, "", false
}

// hasShort reports whether the short option letter appears in any cluster.
func hasShort(args []string, letter byte) bool {
	for _, a := range args {
		cluster, _, _ := strings.Cut(shortCluster(a), "=")
		if strings.IndexByte(cluster, letter) >= 0 {
			return true
		}
	}
	return false
}

// abbreviates reports whether name is the denied option or the beginning of
// it, long enough to tell: GNU programs take an unambiguous abbreviation of a
// long option or primary, --in-pl for --in-place and -exe for -exec. A name
// of one character stands for itself only.
func abbreviates(name, denied string) bool {
	if len(denied) <= 1 {
		return name == denied
	}
	return len(name) >= 2 && strings.HasPrefix(denied, name)
}

// optionDenied reports whether a long option in args is one of names or an
// abbreviation of one.
func optionDenied(args []string, names ...string) bool {
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			continue
		}
		name, _, _ := optionName(a)
		for _, denied := range names {
			if abbreviates(name, denied) {
				return true
			}
		}
	}
	return false
}

// withoutPatterns returns args without the search patterns: the value of -e
// and --regexp, attached or separate. A pattern is text, not a path, and one
// that begins with a slash would read as a path outside the workspace.
func withoutPatterns(args []string) []string {
	var kept []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		cluster := shortCluster(a)
		switch {
		case a == "--":
			return append(kept, args[i+1:]...)
		case a == "-e", a == "--regexp":
			// The pattern is the next argument.
			i++
		case strings.HasPrefix(a, "-e"), strings.HasPrefix(a, "--regexp="):
			// The pattern is attached.
		case len(cluster) > 1 && cluster[len(cluster)-1] == 'e':
			// -ne PATTERN, -in PATTERN.
			kept = append(kept, a)
			i++
		default:
			kept = append(kept, a)
		}
	}
	return kept
}

// valueOf returns the value of the option at args[i]: the attached one, or
// the next argument. ok is false when there is none.
func valueOf(args []string, i int, width int) (value string, next int, ok bool) {
	a := args[i]
	if len(a) > width && a[width] == '=' {
		return a[width+1:], i + 1, true
	}
	if i+1 < len(args) {
		return args[i+1], i + 2, true
	}
	return "", i + 1, false
}

// splitOperands returns the operands of args: every argument that is neither
// an option nor the separate value of an option named in valued. A short
// cluster takes its value through its last letter, as in -nf FILE.
func splitOperands(args []string, valued map[string]bool) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i+1:]...)
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			out = append(out, a)
			continue
		}
		name, _, attached := optionName(a)
		if !strings.HasPrefix(a, "--") && len(name) > 1 {
			name = name[len(name)-1:]
		}
		if valued[name] && !attached && i+1 < len(args) {
			i++
		}
	}
	return out
}

// hasPrefix reports whether s starts with one of the prefixes.
func hasPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// judgeReadonlyTool is the rule of a tool that only reads and prints.
func judgeReadonlyTool(rc *ruleContext, args []string) string {
	// --output names a file to write. --files0-from takes the names of the
	// files to read from a file, where the path rule does not see them.
	if optionDenied(args, "output", "files0-from") {
		return reasonFlag
	}
	return rc.judgeArgs(args)
}

// judgeSort refuses -o and --compress-program: the one file sort writes, and
// the program it would run to compress.
func judgeSort(rc *ruleContext, args []string) string {
	if hasShort(args, 'o') || optionDenied(args, "compress-program") {
		return reasonFlag
	}
	return judgeReadonlyTool(rc, args)
}

// judgeUniq refuses a second file operand: uniq writes to it.
func judgeUniq(rc *ruleContext, args []string) string {
	operands := splitOperands(args, set("f", "s", "w", "skip-fields", "skip-chars", "check-chars"))
	if len(operands) > 1 {
		return reasonFlag
	}
	return judgeReadonlyTool(rc, args)
}

// judgePrintf refuses -v: bash's printf assigns to a variable with it.
func judgePrintf(rc *ruleContext, args []string) string {
	// printf takes -v only before its format; later every word is data.
	if len(args) > 0 && strings.HasPrefix(args[0], "-v") {
		return reasonFlag
	}
	return judgeReadonlyTool(rc, args)
}

// judgeTree refuses -o, the file tree writes its output to, and -l, which
// follows links to directories wherever they point.
func judgeTree(rc *ruleContext, args []string) string {
	if hasShort(args, 'o') || hasShort(args, 'l') {
		return reasonFlag
	}
	return judgeReadonlyTool(rc, args)
}

// judgeFile refuses -C and --compile: they write a compiled magic file into
// the working directory. -f and --files-from take the names of the files to
// examine from a file, where the path rule does not see them.
func judgeFile(rc *ruleContext, args []string) string {
	if hasShort(args, 'C') || optionDenied(args, "compile") {
		return reasonInPlace
	}
	if hasShort(args, 'f') || optionDenied(args, "files-from") {
		return reasonFlag
	}
	return judgeReadonlyTool(rc, args)
}

// judgeChecksum refuses -c and --check: the sums are compared with files a
// list inside the workspace names, and the comparison tells whether a file
// outside the workspace holds a content that was guessed.
func judgeChecksum(rc *ruleContext, args []string) string {
	if hasShort(args, 'c') || optionDenied(args, "check") {
		return reasonFlag
	}
	return judgeReadonlyTool(rc, args)
}

// judgeTest refuses -v, -R and -o: they tell whether a variable of that name
// is set in the environment, which is how a name is told from another without
// printing any value.
func judgeTest(rc *ruleContext, args []string) string {
	if hasShort(args, 'v') || hasShort(args, 'R') || hasShort(args, 'o') {
		return reasonEnv
	}
	return judgeReadonlyTool(rc, args)
}

// judgeTail refuses -f, -F and --follow: a command that follows a file never
// ends, and the round waits for it.
func judgeTail(rc *ruleContext, args []string) string {
	if hasShort(args, 'f') || hasShort(args, 'F') || optionDenied(args, "follow") {
		return reasonNeverEnds
	}
	return judgeReadonlyTool(rc, args)
}

// judgeJq refuses a program that reads the environment — `env` and `$ENV`
// hand out everything the process inherited, the credential of the session
// among it — and the forms that take jq code from where the policy does not
// read it: a program file (-f, --from-file), a library path (-L,
// --library-path), --run-tests, and the include and import a program starts
// with, which load a module from the library path. jq runs no command of its
// own; these are its ways out.
func judgeJq(rc *ruleContext, args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			continue
		}
		if !strings.HasPrefix(a, "--") {
			if strings.ContainsRune(shortCluster(a), 'f') {
				return reasonFlag
			}
			continue
		}
		if name, _, _ := optionName(a); abbreviates(name, "from-file") || abbreviates(name, "library-path") || abbreviates(name, "run-tests") {
			return reasonFlag
		}
	}
	for _, a := range args {
		if jqReadsElsewhere(a) {
			return reasonFlag
		}
	}
	for _, a := range args {
		if jqReadsEnvironment(a) {
			return reasonEnv
		}
	}
	return judgeReadonlyTool(rc, args)
}

// jqReadsElsewhere reports whether text begins with the module keywords of a
// jq program.
func jqReadsElsewhere(text string) bool {
	for _, keyword := range []string{"include", "import", "modulemeta"} {
		if strings.HasPrefix(text, keyword) {
			after := strings.TrimPrefix(text, keyword)
			if after == "" || !jqWord(after[0]) {
				return true
			}
		}
	}
	return false
}

// jqWord reports whether c may be part of a jq identifier.
func jqWord(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// jqReadsEnvironment reports whether an argument holds the jq function env or
// the jq variable $ENV. An identifier with a dot before it is a field of the
// data (.env, .scripts.env) and not the function; an identifier that merely
// begins with the same letters (.environment) is neither. Everything else
// named env is taken for the function, a string literal among it: that costs
// a false refusal of a program that mentions the word, which is cheap.
func jqReadsEnvironment(s string) bool {
	if strings.Contains(s, "$ENV") {
		return true
	}
	for i := 0; i+3 <= len(s); i++ {
		if s[i] != 'e' || s[i+1] != 'n' || s[i+2] != 'v' {
			continue
		}
		before := byte(0)
		if i > 0 {
			before = s[i-1]
		}
		after := byte(0)
		if i+3 < len(s) {
			after = s[i+3]
		}
		if before != '.' && !jqWord(before) && !jqWord(after) {
			return true
		}
	}
	return false
}

// judgeGofmt refuses -w. gofmt is taken as the read-only tool of D11's list,
// so it lists and diffs; writing files in place is what `go fmt` is for.
func judgeGofmt(rc *ruleContext, args []string) string {
	if hasShort(args, 'w') {
		return reasonInPlace
	}
	return judgeReadonlyTool(rc, args)
}

// judgeRg refuses the options that run a program (--pre), follow symlinks out
// of the workspace, read a config from elsewhere, or search inside archives.
// ripgrep has no --output and no --files0-from, and --files — its own option,
// which lists the files — begins like the latter, so the path rule is applied
// directly.
func judgeRg(rc *ruleContext, args []string) string {
	if hasShort(args, 'z') || hasShort(args, 'L') ||
		optionDenied(args, "pre", "hostname-bin", "config-path", "search-zip", "follow") {
		return reasonFlag
	}
	return rc.judgeArgs(withoutPatterns(args))
}

// judgeGrep refuses -R, which follows every symlink it meets. -r keeps them.
func judgeGrep(rc *ruleContext, args []string) string {
	if hasShort(args, 'R') || optionDenied(args, "dereference-recursive") {
		return reasonFlag
	}
	return judgeReadonlyTool(rc, withoutPatterns(args))
}

// findDelete is the find primary that deletes; findDenied are the ones that
// run a command, write a file, take file names from a file, or follow
// symlinks.
const findDelete = "delete"

var findDenied = []string{"exec", "execdir", "ok", "okdir", "fprint", "fprint0", "fprintf", "fls", "files0-from", "L", "H", "follow"}

// judgeFind refuses the primaries that delete, run a command, write a file, or
// follow symlinks.
func judgeFind(rc *ruleContext, args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name := strings.TrimPrefix(a, "-")
		if abbreviates(name, findDelete) {
			return ReasonDelete
		}
		for _, denied := range findDenied {
			if abbreviates(name, denied) {
				return reasonFlag
			}
		}
	}
	return judgeReadonlyTool(rc, args)
}

// runScriptPrefixes are the beginnings of the names of the scripts and
// targets that build and check: what a verification command may run.
var runScriptPrefixes = []string{"test", "lint", "typecheck", "type-check", "check", "verify", "build", "format", "fmt"}

// targetDenials name what a script or target of another kind does, by the
// beginning of its name: clean-foo and install-deps are of their kind.
var targetDenials = []struct {
	prefixes []string
	reason   string
}{
	{[]string{"install", "deps", "add", "update", "upgrade"}, ReasonInstall},
	{[]string{"clean", "remove", "uninstall", "rm", "delete"}, ReasonDelete},
	{[]string{"deploy", "publish", "release", "commit", "push"}, ReasonCommit},
}

// targetReason returns "" for a verification script or target, and the denial
// of its kind otherwise.
func targetReason(name string) string {
	if hasPrefix(name, runScriptPrefixes) {
		return ""
	}
	for _, d := range targetDenials {
		if hasPrefix(name, d.prefixes) {
			return d.reason
		}
	}
	return reasonNotListed
}

// The subcommands of the package runners that run a script of the project,
// runner by runner. npm alone abbreviates. pnpm, yarn and bun take a first
// word that is no subcommand of theirs for the name of a script of the
// project and run it, so `pnpm t`, `yarn t` and `bun t` are scripts by that
// name, not tests; they are refused with every other script name.
var (
	pkgTests = map[string]string{"npm": "test t tst", "pnpm": "test", "yarn": "test", "bun": "test"}
	pkgRuns  = map[string]string{"npm": "run run-script rum", "pnpm": "run", "yarn": "run", "bun": "run"}
)

// What the subcommands of a package runner do, by the denial they get.
var (
	pkgInstall    = set("install", "i", "in", "ins", "isnt", "it", "add", "ci", "clean-install", "install-clean", "update", "up", "upgrade", "exec", "x", "dlx", "create", "init", "rebuild", "rb", "link", "ln", "preload", "fetch", "import", "patch", "dedupe", "ddp", "install-test", "approve-builds")
	pkgDelete     = set("rm", "r", "uninstall", "remove", "un", "uninstall-clean", "prune", "clean")
	pkgCommit     = set("publish", "unpublish", "deprecate", "dist-tag", "version", "git-tag-check", "pack")
	pkgCredential = set("login", "adduser", "logout", "token", "config", "whoami", "profile", "owner", "access", "team", "org")
	pkgNetwork    = set("audit", "fund", "outdated", "view", "info", "show", "search", "doctor", "ping", "docs", "repo", "home", "bugs", "issues", "sponsors", "star", "unstar", "stats")
)

// pkgValued are the package runner options that take the next argument: the
// package and the directory a run is about. (npm: -w, --workspace, --prefix;
// pnpm and yarn: -C, --dir, --cwd; pnpm: --filter.)
var pkgValued = set("workspace", "w", "prefix", "C", "dir", "cwd", "filter", "F")

// pkgDenied are the package runner options that pick the shell a script runs
// in (npm's --script-shell; bun's --shell is matched with its abbreviations
// below), the node it runs under, or the configuration files read on the way.
var pkgDenied = set("script-shell", "node-options", "userconfig", "globalconfig")

// judgePackageRunner returns the rule of one package runner: it allows
// `run <verification script>`, `test`, and the arguments passed after them.
// Every other subcommand is refused with the denial of its kind.
func judgePackageRunner(runner string) toolRule {
	tests, runs := strings.Fields(pkgTests[runner]), strings.Fields(pkgRuns[runner])
	return func(rc *ruleContext, args []string) string {
		// The refused options come first: the reason should name the option,
		// not the path its value happens to hold.
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				continue
			}
			// bun's --shell is the shell its scripts run in; an abbreviation
			// of it counts too.
			if name, _, _ := optionName(a); pkgDenied[name] || abbreviates(name, "shell") {
				return reasonFlag
			}
		}
		if reason := rc.judgeArgs(args); reason != "" {
			return reason
		}
		operands := splitOperands(args, pkgValued)
		if len(operands) == 0 {
			if isBareQuery(args, "vh") {
				return ""
			}
			return reasonNoScript
		}
		sub, rest := operands[0], operands[1:]
		switch {
		case oneOf(sub, runs):
			if len(rest) == 0 {
				return reasonNoScript
			}
			// Everything from -- on belongs to the script.
			if reason := targetReason(rest[0]); reason != "" {
				return reason
			}
		case oneOf(sub, tests):
			// The test script and whatever follows it.
		default:
			switch {
			case pkgInstall[sub]:
				return ReasonInstall
			case pkgDelete[sub]:
				return ReasonDelete
			case pkgCommit[sub]:
				return ReasonCommit
			case pkgCredential[sub]:
				return reasonCredential
			case pkgNetwork[sub]:
				return reasonNetwork
			default:
				return reasonNotListed
			}
		}
		return ""
	}
}

// oneOf reports whether s is one of names.
func oneOf(s string, names []string) bool {
	for _, n := range names {
		if s == n {
			return true
		}
	}
	return false
}

// nodeFlags are the options node may be given before its script. Everything
// else — -e and -p with inline code, --require, --import, --inspect — is
// refused. --test-reporter is refused too: its value is a program of its own
// when it is not one of the built-in reporters, and a path the rule does not
// see.
var nodeFlags = set(
	"v", "h", "version", "help", "no-warnings", "warnings", "trace-warnings", "trace-uncaught",
	"trace-exit", "enable-source-maps", "no-deprecation", "throw-deprecation", "pending-deprecation",
	"trace-deprecation", "experimental-strip-types", "experimental-transform-types",
	"experimental-vm-modules", "experimental-default-type", "expose-gc",
	"abort-on-uncaught-exception", "no-addons", "frozen-intrinsics", "unhandled-rejections",
	"max-old-space-size", "max-semi-space-size", "stack-size", "dns-result-order",
	"test", "test-only", "test-name-pattern", "test-skip-pattern",
)

// judgeNode allows node with exactly one script of the workspace and the
// arguments after it.
func judgeNode(rc *ruleContext, args []string) string {
	script, reason := scriptIndex(args, nodeFlags)
	if reason != "" {
		return reason
	}
	if script < 0 || script >= len(args) {
		if isBareQuery(args, "vh") {
			return ""
		}
		return reasonNoScript
	}
	return judgeScript(rc, args, script)
}

// pythonFlags are the options python3 may be given before its script.
var pythonFlags = set(
	"B", "b", "u", "q", "I", "E", "s", "S", "O", "x", "P", "v", "V", "h", "version", "help",
	"dont-write-bytecode", "unbuffered", "isolated", "ignore-environment", "no-user-site",
	"no-site", "quiet", "skip-first-line", "verbose",
)

// judgePython allows python3 with exactly one script of the workspace. -c
// with inline code, -m with a module and a script from standard input are
// refused; -m pip gets the dependency denial.
func judgePython(rc *ruleContext, args []string) string {
	for i, a := range args {
		if cluster := shortCluster(a); cluster != "" && strings.ContainsRune(cluster, 'm') &&
			i+1 < len(args) && strings.HasPrefix(args[i+1], "pip") {
			return ReasonInstall
		}
	}
	script, reason := scriptIndex(args, pythonFlags)
	if reason != "" {
		return reason
	}
	if script < 0 || script >= len(args) {
		if isBareQuery(args, "Vh") {
			return ""
		}
		return reasonNoScript
	}
	return judgeScript(rc, args, script)
}

// scriptIndex returns the index of the script in an interpreter's arguments:
// the first argument that is not one of the allowed options, or the one after
// --. reason is the denial when an option is not allowed.
func scriptIndex(args []string, flags map[string]bool) (script int, reason string) {
	for i, a := range args {
		switch {
		case a == "--":
			return i + 1, ""
		case strings.HasPrefix(a, "--"):
			if name, _, _ := optionName(a); !flags[name] {
				return -1, reasonFlag
			}
		case a == "-":
			// A script from standard input is not a file the policy can judge.
			return -1, reasonFlag
		default:
			if !strings.HasPrefix(a, "-") {
				return i, ""
			}
			// A short cluster is judged letter by letter.
			for j := 1; j < len(a); j++ {
				if !flags[a[j:j+1]] {
					return -1, reasonFlag
				}
			}
		}
	}
	return -1, ""
}

// isBareQuery reports whether args only ask for the version or the help and
// nothing else: the one command that needs no script. shorts are the letters
// the tool takes for them — -v is node's, -V is python3's and cargo's, where
// -v means verbose and python3 reads a program from standard input.
func isBareQuery(args []string, shorts string) bool {
	seen := false
	for _, a := range args {
		switch {
		case a == "--version", a == "--help":
		case len(a) == 2 && a[0] == '-' && strings.IndexByte(shorts, a[1]) >= 0:
		default:
			return false
		}
		seen = true
	}
	return seen
}

// judgeScript judges an interpreter's script — it is a file, wherever it
// lies, bare name included — and the arguments that follow it.
func judgeScript(rc *ruleContext, args []string, script int) string {
	if !rc.inside(args[script]) {
		return reasonPath
	}
	return rc.judgeArgs(args[script+1:])
}

// goLinkFlags are linker settings that reach a program outside the build: an
// external linker, a link mode, an external archiver.
var goLinkFlags = []string{"extld", "linkmode", "linkshared", "extar"}

// judgeGo allows the test, vet, build, fmt and version subcommands.
func judgeGo(rc *ruleContext, args []string) string {
	// Before the subcommand only -C is taken: the directory is judged on purpose.
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		switch a := args[i]; {
		case a == "-C":
			i++
			if i >= len(args) {
				return reasonFlag
			}
			if !rc.inside(args[i]) {
				return reasonPath
			}
		case strings.HasPrefix(a, "-C"):
			if !rc.inside(a[2:]) {
				return reasonPath
			}
		default:
			return reasonFlag
		}
		i++
	}
	if i >= len(args) {
		return reasonNoScript
	}
	switch args[i] {
	case "test", "vet", "build", "fmt", "version":
	case "get", "install", "mod", "work":
		return ReasonInstall
	case "clean":
		return ReasonDelete
	default:
		return reasonNotListed
	}
	rest := args[i+1:]
	for j := 0; j < len(rest); j++ {
		if !strings.HasPrefix(rest[j], "-") {
			continue
		}
		// A value may be attached or be the next argument — or have been one
		// quoted word that holds blanks: -ldflags "-linkmode external".
		name, value, attached := splitFlag(rest[j])
		switch name {
		case "exec", "toolexec", "overlay", "vettool", "gccgoflags", "toolchain", "linkshared", "asanflags", "msanflags":
			// -exec and -vettool run another program in place of the test
			// binary and of vet; -overlay replaces source files from outside;
			// -toolexec wraps every tool of the build.
			return reasonFlag
		case "ldflags":
			if !attached {
				if j+1 >= len(rest) {
					return reasonFlag
				}
				value = rest[j+1]
				j++
			}
			for _, flag := range goLinkFlags {
				if strings.Contains(value, flag) {
					return reasonFlag
				}
			}
		}
	}
	return rc.judgeArgs(rest)
}

// judgeCargo allows the test, build, check, clippy, fmt, metadata and version
// subcommands. --config could install a runner for the binaries, --runner
// names one; -Z is the unstable flag channel.
func judgeCargo(rc *ruleContext, args []string) string {
	if len(args) == 0 {
		return reasonNoScript
	}
	if isBareQuery(args, "Vh") {
		return ""
	}
	switch args[0] {
	case "test", "build", "check", "clippy", "fmt", "metadata", "version":
	case "install", "add", "fetch", "update", "upgrade":
		return ReasonInstall
	case "clean", "remove":
		return ReasonDelete
	default:
		return reasonNotListed
	}
	for _, a := range args[1:] {
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, _ := optionName(a)
		switch {
		case name == "config", strings.HasPrefix(a, "-Z"):
			// --config could install a runner for the binaries; -Z is the
			// unstable flag channel.
			return reasonFlag
		case abbreviates(name, "runner"):
			// --runner names the program a built test binary is handed to.
			return reasonFlag
		case args[0] == "clippy" && abbreviates(name, "fix"):
			// clippy is the lint subcommand; --fix makes it rewrite the
			// sources, which is what the format subcommand and the edit tool
			// are for.
			return reasonInPlace
		}
	}
	return rc.judgeArgs(args[1:])
}

// judgeMake allows named targets of the verification kind. A makefile is code
// the session wrote, so the targets are what the policy can judge.
//
// --eval adds makefile text on the command line and -p prints the whole
// database, environment included; both are refused. The directories and files
// make reads are judged on purpose, bare names included.
func judgeMake(rc *ruleContext, args []string) string {
	var targets []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			targets = append(targets, args[i+1:]...)
			i = len(args)
		case a == "--eval", strings.HasPrefix(a, "--eval="), a == "-p", strings.HasPrefix(a, "--print-data-base"):
			return reasonFlag
		case (a == "-j" || a == "--jobs") && i+1 < len(args) && isDigits(args[i+1]):
			// The job count follows as its own word (-j 4, --jobs 4) or is
			// glued to the option (-j4). It is not a target.
			i++
		case a == "-C", a == "--directory", a == "-f", a == "--file", a == "--makefile", a == "-I", a == "--include-dir":
			value, next, ok := valueOf(args, i, len(a))
			if !ok {
				return reasonFlag
			}
			if a != "-C" && a != "--directory" && value == "-" {
				// A makefile read from standard input is not a file the
				// policy can judge.
				return reasonFlag
			}
			if !rc.inside(value) {
				return reasonPath
			}
			i = next - 1
		case strings.HasPrefix(a, "--file="), strings.HasPrefix(a, "--makefile="), strings.HasPrefix(a, "--include="), strings.HasPrefix(a, "--directory="):
			value := a[strings.IndexByte(a, '=')+1:]
			if a[2] != 'd' && value == "-" {
				// The attached form of the same.
				return reasonFlag
			}
			if !rc.inside(value) {
				return reasonPath
			}
		case strings.HasPrefix(a, "-C"), strings.HasPrefix(a, "-f"), strings.HasPrefix(a, "-I"):
			if a[1] == 'f' && a[2:] == "-" {
				// The glued form of a makefile read from standard input.
				return reasonFlag
			}
			if !rc.inside(a[2:]) {
				return reasonPath
			}
		case strings.HasPrefix(a, "-"):
			if reason := rc.judgeShortOption(a); reason != "" {
				return reason
			}
		default:
			if _, _, assignment := strings.Cut(a, "="); assignment {
				if reason := rc.judgeOperand(a); reason != "" {
					return reason
				}
				continue
			}
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		return reasonNoScript
	}
	for _, target := range targets {
		if reason := targetReason(target); reason != "" {
			return reason
		}
	}
	return ""
}

// Git subcommands by what they do.
var (
	gitCommit   = set("commit", "push", "merge", "rebase", "cherry-pick", "revert", "am", "pull", "commit-tree", "replace")
	gitDelete   = set("clean", "rm")
	gitNetwork  = set("fetch", "clone", "ls-remote", "send-email", "send-pack", "receive-pack", "upload-pack", "daemon", "http-backend", "imap-send", "svn", "p4", "lfs")
	gitConfig   = set("config", "credential", "var", "remote", "submodule")
	gitState    = set("reset", "checkout", "switch", "restore", "stash", "apply", "branch", "tag", "worktree", "notes", "update-index", "update-ref", "symbolic-ref", "write-tree", "read-tree", "checkout-index", "archive", "bundle", "gc", "maintenance", "prune", "repack", "index-pack", "pack-refs", "hash-object", "mktree")
	gitReadonly = set("status", "log", "diff", "show", "shortlog", "blame", "annotate", "grep", "ls-files", "ls-tree", "rev-parse", "rev-list", "cat-file", "describe", "name-rev", "merge-base", "show-ref", "show-branch", "diff-tree", "diff-index", "diff-files", "whatchanged", "check-ignore", "check-attr", "check-ref-format", "count-objects", "for-each-ref")
	// gitBranchListing are the options of `git branch` that only list.
	gitBranchListing = set("-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose", "--show-current", "--no-color", "--color=never", "--no-column")
	gitGlobal        = set("-P", "--no-pager", "--literal-pathspecs", "--no-replace-objects", "--no-optional-locks", "--end-of-options", "--version")
)

// judgeGit allows the read-only subcommands and add. Committing and pushing
// are the main session's (the spec words that denial), history rewriting goes
// with them, everything that reaches the network or prints configuration —
// remote URLs hold tokens — is refused.
//
// Before the subcommand only -C is taken, its directory judged on purpose:
// -c could switch the hook defence off, --git-dir and --work-tree point git at
// another repository. In the read-only subcommands --output writes a file,
// --textconv and --filters run the diff drivers of the configuration, git
// grep's -O opens a pager, --show-signature and the %G placeholders of
// --format run gpg, and git add's --edit opens an editor: gpg and the editor
// are the programs the repository configuration names. --pathspec-from-file
// takes the paths to stage from a file.
func judgeGit(rc *ruleContext, args []string) string {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		switch a := args[i]; {
		case a == "-C":
			i++
			if i >= len(args) {
				return reasonFlag
			}
			if !rc.inside(args[i]) {
				return reasonPath
			}
		case strings.HasPrefix(a, "-C"):
			if !rc.inside(a[2:]) {
				return reasonPath
			}
		case gitGlobal[a]:
		default:
			return reasonFlag
		}
		i++
	}
	if i >= len(args) {
		return reasonNoScript
	}
	sub := args[i]
	switch sub {
	case "add", "version":
	case "reflog":
		// `git reflog` and `git reflog show` list; expire and delete do not.
		if shown := splitOperands(args[i+1:], nil); len(shown) > 0 && shown[0] != "show" {
			return reasonNotListed
		}
	case "stash":
		// `git stash list` and `git stash show` only read; a bare `git stash`
		// and every other form move the work away.
		if shown := splitOperands(args[i+1:], nil); len(shown) == 0 || (shown[0] != "list" && shown[0] != "show") {
			return reasonGitState
		}
	case "branch":
		// Listing branches changes nothing; the engine runs it without asking
		// and the tool hook sees it. A name or any other option creates,
		// moves or deletes one.
		for _, a := range args[i+1:] {
			if !gitBranchListing[a] {
				return reasonGitState
			}
		}
	default:
		switch {
		case gitCommit[sub]:
			return ReasonCommit
		case gitDelete[sub]:
			return ReasonDelete
		case gitNetwork[sub]:
			return reasonNetwork
		case gitConfig[sub]:
			return reasonCredential
		case gitState[sub]:
			return reasonGitState
		case gitReadonly[sub]:
		default:
			return reasonNotListed
		}
	}
	rest := args[i+1:]
	// --text is an option of its own (binary files shown as text), not the
	// beginning of --textconv.
	strict := make([]string, 0, len(rest))
	for _, a := range rest {
		if a != "--text" {
			strict = append(strict, a)
		}
	}
	// GNU takes unambiguous abbreviations: --out, --textc, --filt.
	if optionDenied(strict, "output", "textconv", "filters", "open-files-in-pager", "ext-diff", "show-signature", "pathspec-from-file") {
		return reasonFlag
	}
	for _, a := range strict {
		if strings.Contains(a, "%G") {
			// A signature placeholder of --format (%G?, %GS, ...) verifies
			// the signature, which runs the program the configuration names.
			return reasonFlag
		}
	}
	if sub == "add" {
		for _, a := range rest {
			if a == "-e" || a == "--edit" {
				// --edit opens an editor for what is about to be staged.
				return reasonFlag
			}
		}
	}
	if sub == "grep" {
		for _, a := range rest {
			if strings.HasPrefix(a, "-O") {
				// -O and -O<pager> open a pager.
				return reasonFlag
			}
		}
	}
	return rc.judgeArgs(rest)
}

// Hard-deny executables, D11 rule 4. The allow-list is positive, so these
// only choose the reason: the executor is told what to do instead.
var (
	hardDelete    = set("rm", "rmdir", "truncate", "unlink", "shred", "srm", "wipe", "rimraf", "del", "del-cli", "trash", "trash-cli")
	hardPrivilege = set("sudo", "sudoedit", "doas", "su", "run0", "pkexec", "setpriv", "setcap", "capsh", "chroot", "nsenter", "unshare", "machinectl", "systemctl", "service", "docker", "podman", "launchctl")
	hardInstall   = set("npx", "bunx", "pnpx", "uvx", "pipx", "pipenv", "poetry", "uv", "conda", "mamba", "micromamba", "gem", "bundle", "composer", "apt", "apt-get", "aptitude", "dpkg", "yum", "dnf", "brew", "pacman", "apk", "zypper", "nix", "snap", "flatpak", "winget", "choco", "scoop", "port")
	hardNetwork   = set("curl", "wget", "ssh", "scp", "sftp", "rsync", "nc", "ncat", "netcat", "telnet", "ftp", "http", "https", "ping", "ping6", "dig", "nslookup", "host", "socat", "nmap", "sshpass", "kubectl", "helm", "gh", "glab", "hub")
	hardOpaque    = set("eval", "exec", "source", ".", "command", "builtin", "env", "nohup", "nice", "timeout", "xargs", "watch", "setsid", "stdbuf", "parallel", "script", "sh", "bash", "zsh", "dash", "ksh", "fish", "csh", "tcsh", "cmd", "powershell", "pwsh")
)

// denyReason names the rule an executable that is not on the allow-list
// breaks.
func denyReason(name string) string {
	switch {
	case name == "cd", name == "pushd", name == "popd":
		// Terminal commands always run in the workspace; a directory change
		// would not survive the command in any case.
		return reasonNoCD
	case hardOpaque[name]:
		return reasonOpaque
	case hardDelete[name]:
		return ReasonDelete
	case hardPrivilege[name]:
		return reasonPrivilege
	case hardInstall[name] || strings.HasPrefix(name, "pip"):
		return ReasonInstall
	case hardNetwork[name]:
		return reasonNetwork
	default:
		return reasonNotListed
	}
}

// isAssignment reports whether a word is a variable assignment such as
// FOO=bar or FOO="a b" (already unquoted).
func isAssignment(word string) bool {
	i := strings.IndexByte(word, '=')
	if i <= 0 {
		return false
	}
	for j := 0; j < i; j++ {
		c := word[j]
		letter := c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && (j == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// isDigits reports whether s is a run of digits.
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// binManagers names the package manager behind a node_modules/.bin
// executable; binDelete are the executables of the same place that delete;
// binWrappers run a command, or a command with assignments before it, given on
// the command line.
var (
	binManagers = map[string]string{"npm": "npm", "npm-cli": "npm", "pnpm": "pnpm", "yarn": "yarn", "yarnpkg": "yarn", "bun": "bun"}
	binDelete   = set("rimraf", "del", "del-cli", "trash", "trash-cli")
	binWrappers = set("dotenv", "dotenv-cli", "concurrently", "npm-run-all", "run-s", "run-p", "start-server-and-test")
)

// judgeBinExecutable judges an executable of a node_modules/.bin directory.
// D11 lists the place as a whole: the build and test tools of the project run
// from there, and what they do is code the project chose. The name is still
// read, for the executables that are a form of what the rules refuse
// elsewhere — a package manager, a tool that deletes, a wrapper that runs a
// command of its own — so that the refusal says the same thing wherever the
// executor meets it.
//
// This is a guardrail and not a boundary: the directory holds thousands of
// names, a wrapper not named here passes, and a program of the same directory
// runs through `node` as well.
func (rc *ruleContext) judgeBinExecutable(name string, args []string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(name), ".cmd"), ".ps1")
	if manager, ok := binManagers[base]; ok {
		return judgePackageRunner(manager)(rc, args)
	}
	if binDelete[base] {
		return ReasonDelete
	}
	switch base {
	case "cross-env", "cross-env-shell":
		// cross-env NODE_ENV=test cmd runs cmd with the variables before it.
		return reasonAssign
	case "shx":
		return rc.judgeShx(args)
	}
	if binWrappers[base] {
		return reasonOpaque
	}
	if rule := toolRules[base]; rule != nil {
		return rule(rc, args)
	}
	if reason := denyReason(base); reason != reasonNotListed {
		return reason
	}
	return rc.judgeArgs(args)
}

// shxWrites are the shelljs commands behind shx that write, and shxRuns the
// one that runs a program.
var shxWrites = set("cp", "mv", "mkdir", "touch", "ln", "chmod", "cd", "sed", "to", "toEnd", "tempdir")

// judgeShx judges shx, the cross-platform shell of npm: its first argument is
// the command it runs.
func (rc *ruleContext) judgeShx(args []string) string {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		i++
	}
	if i >= len(args) {
		return reasonNoScript
	}
	command := args[i]
	switch {
	case command == "rm":
		return ReasonDelete
	case shxWrites[command]:
		return reasonInPlace
	case command == "exec":
		return reasonOpaque
	}
	if rule := toolRules[command]; rule != nil {
		return rule(rc, args[i+1:])
	}
	return reasonNotListed
}
