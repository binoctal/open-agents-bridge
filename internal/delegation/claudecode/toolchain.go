package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The toolchain check is the one place the engine looks at the machine the
// bridge runs on before a session is started: a session of this engine is run
// by the adapter under Node.js, and a bridge started from a terminal with a
// thin PATH gets a Node.js that is too old.

// FallbackMinNode is the Node.js a session needs when the adapter's own
// manifest cannot be read: what the manifest of the adapter version the bridge
// pins declares. The manifest wins whenever it is there.
const FallbackMinNode = "22"

const (
	// toolchainTimeout bounds asking node for its version.
	toolchainTimeout = 5 * time.Second
	// ToolchainHint ends every message of the check: the bridge runs with the
	// PATH it was started with, so the fix is always to start it again.
	ToolchainHint = "请在带完整工具链的终端里重启 bridge"
)

// nodeVersionLine is what `node --version` answers: v22, v22.3, v22.3.1.
var nodeVersionLine = regexp.MustCompile(`^v(\d+)(?:\.(\d+))?(?:\.(\d+))?`)

// ToolchainIssue says what the environment of the bridge lacks for a session
// of this engine, "" when nothing is missing: node must be on pathEnv and be
// at least the version the adapter needs, and git must be on it too. It runs
// `node --version` and nothing else, with an environment of a PATH and a home
// alone.
func (e *Engine) ToolchainIssue(pathEnv string) string {
	node := findExecutable(pathEnv, "node")
	if node == "" {
		return "PATH 里找不到 node：委托会话靠 Node.js 运行。" + ToolchainHint
	}
	actual, problem := askNodeVersion(node, pathEnv)
	if problem != "" {
		return problem + "。" + ToolchainHint
	}
	major, minor := e.minNode()
	if actual.major < major || actual.major == major && actual.minor < minor {
		return fmt.Sprintf("PATH 里的 node（%s）是 %s，委托会话需要 Node.js %s 或更新的版本。%s",
			node, actual.String(), nodeNeed(major, minor), ToolchainHint)
	}
	if findExecutable(pathEnv, "git") == "" {
		return "PATH 里找不到 git：委托工作区和每轮的改动清单都靠 git。" + ToolchainHint
	}
	return ""
}

type nodeVersion struct {
	major, minor int
}

func (v nodeVersion) String() string {
	if v.minor == 0 {
		return "v" + strconv.Itoa(v.major)
	}
	return "v" + strconv.Itoa(v.major) + "." + strconv.Itoa(v.minor)
}

// nodeNeed names the lowest version that is enough.
func nodeNeed(major, minor int) string {
	if minor == 0 {
		return strconv.Itoa(major)
	}
	return strconv.Itoa(major) + "." + strconv.Itoa(minor)
}

// findExecutable returns the first executable called name on a PATH, "" when
// there is none. An empty entry of the PATH is the current directory, as the
// shell reads it.
func findExecutable(pathEnv, name string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return ""
}

// askNodeVersion runs `node --version` and reads the answer.
func askNodeVersion(node, pathEnv string) (nodeVersion, string) {
	ctx, cancel := context.WithTimeout(context.Background(), toolchainTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--version")
	// Nothing of the bridge's own environment reaches the process: a version
	// print needs a PATH and a home and nothing else.
	cmd.Env = []string{"PATH=" + pathEnv, "HOME=" + os.Getenv("HOME")}
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nodeVersion{}, fmt.Sprintf("node（%s）在 %s 内没有报出版本", node, toolchainTimeout)
		}
		return nodeVersion{}, fmt.Sprintf("node（%s）运行不起来（%v）", node, exitText(err))
	}
	return parseNodeVersion(strings.TrimSpace(string(out)))
}

// exitText names why a process ended, without its output.
func exitText(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "退出码 " + strconv.Itoa(exitErr.ExitCode())
	}
	return err.Error()
}

// parseNodeVersion reads the line of `node --version`.
func parseNodeVersion(line string) (nodeVersion, string) {
	m := nodeVersionLine.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return nodeVersion{}, "node 报的版本读不出来（" + truncateForMessage(line) + "）"
	}
	major, _ := strconv.Atoi(m[1])
	minor := 0
	if m[2] != "" {
		minor, _ = strconv.Atoi(m[2])
	}
	return nodeVersion{major: major, minor: minor}, ""
}

// truncateForMessage keeps a short line short for a message.
func truncateForMessage(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 60 {
		s = s[:60] + "…"
	}
	if s == "" {
		return "空的一行"
	}
	return s
}

// minNode is the lowest Node.js the adapter says it needs, from its manifest;
// the fixed floor when there is no manifest or it does not say.
func (e *Engine) minNode() (major, minor int) {
	if major, minor, ok := nodeFloor(readEnginesNode(e.adapterManifest)); ok {
		return major, minor
	}
	major, minor, _ = nodeFloor(">=" + FallbackMinNode)
	return major, minor
}

// readEnginesNode returns the `engines.node` range of a package manifest, ""
// when the file cannot be read or has none.
func readEnginesNode(manifest string) string {
	data, err := os.ReadFile(manifest)
	if err != nil {
		return ""
	}
	var pkg struct {
		Engines struct {
			Node string `json:"node"`
		} `json:"engines"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return ""
	}
	return strings.TrimSpace(pkg.Engines.Node)
}

// nodeFloor reads the lowest version a range of a manifest allows: ">=22",
// ">=20.10.0", "^22.1", "~22", or one exact version. ok is false for anything
// else — "*", a bare upper bound, a range that does not start with one of
// these — which means the manifest does not say.
func nodeFloor(spec string) (major, minor int, ok bool) {
	// A range is comparators side by side; the lowest one allowed is the
	// first that names a floor.
	for _, part := range strings.FieldsFunc(spec, func(r rune) bool { return r == ' ' || r == '|' || r == ',' }) {
		switch {
		case strings.HasPrefix(part, ">="):
			return versionNumbers(part[2:])
		case strings.HasPrefix(part, "^"), strings.HasPrefix(part, "~"):
			return versionNumbers(part[1:])
		case strings.HasPrefix(part, ">"), strings.HasPrefix(part, "<"):
			// An upper bound says nothing about where the range starts.
			continue
		}
		return versionNumbers(strings.TrimPrefix(part, "="))
	}
	return 0, 0, false
}

// versionNumbers reads "22", "22.3" or "22.3.1".
func versionNumbers(v string) (major, minor int, ok bool) {
	fields := strings.Split(strings.TrimSpace(v), ".")
	if len(fields) == 0 || len(fields) > 3 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, false
	}
	if len(fields) > 1 {
		if minor, err = strconv.Atoi(fields[1]); err != nil {
			return 0, 0, false
		}
	}
	return major, minor, true
}
