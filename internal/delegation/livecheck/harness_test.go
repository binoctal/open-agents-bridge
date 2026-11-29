//go:build livecheck

// Package livecheck holds opt-in experiments against the real Claude Code
// engine this machine has installed (the claude-code-acp adapter under the
// bridge's agent directory). Nothing here runs unless built with
// `-tags livecheck` and started with OA_LIVECHECK=1:
//
//	OA_LIVECHECK=1 OA_LIVECHECK_NODE_BIN=<directory of a node >= 20.10> go -C <bridge> test -tags livecheck -count=1 -run '<name>' -v ./internal/delegation/livecheck/
//
// The adapter is read from the bridge's agent directory of the user running
// the tests (OA_LIVECHECK_ADAPTER names another copy); OA_LIVECHECK_NODE_BIN
// is required because the engine's PATH is built from scratch.
//
// Every experiment builds its own world under t.TempDir(): a home directory,
// a bridge configuration directory that only links to the installed adapter,
// a git repository and its delegated worktree, and a loopback stand-in for
// the model platform. The engine's environment is built from an allow-list,
// so no variable of the test process — above all no credential — reaches it.
package livecheck

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/claudecode"
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/session"
)

// realHome is the home directory of the user running the tests, read when the
// package loads: an experiment replaces HOME with one of its own.
var realHome, _ = os.UserHomeDir()

// defaultAdapterDir is the installed adapter the experiments read from (never
// write to): the bridge's agent directory of that user, unless
// OA_LIVECHECK_ADAPTER names another copy.
var defaultAdapterDir = func() string {
	if v := os.Getenv("OA_LIVECHECK_ADAPTER"); v != "" {
		return v
	}
	return filepath.Join(realHome, ".open-agents-bridge", "agents", "claude")
}()

// defaultNodeBin is the directory holding the node the engine runs on, as
// OA_LIVECHECK_NODE_BIN names it; "" when nothing was named. It has no default
// on purpose: the adapter needs a node >= 20.10, and which installation on a
// machine has one differs from machine to machine.
var defaultNodeBin = os.Getenv("OA_LIVECHECK_NODE_BIN")

const (
	// The adapter version the bridge pins; the tap (see below) is installed
	// under the same name and version so the bridge resolves it.
	adapterPackage = "@agentclientprotocol/claude-agent-acp"
	adapterVersion = "0.101.0"
	// rigEnv marks every process an experiment starts, so it can be found
	// again in /proc.
	rigEnv = "OA_LIVECHECK_RIG"
)

const (
	handshakeTimeout = 75 * time.Second
	turnTimeout      = 90 * time.Second
	// clip bounds what is printed of a text.
	clip = 220
)

// passthrough is what the engine's environment keeps from the test process.
var passthrough = []string{"LANG", "LC_ALL", "LC_CTYPE", "TZ", "TMPDIR"}

// requireLive skips an experiment unless it was opted into.
func requireLive(t *testing.T) {
	t.Helper()
	if os.Getenv("OA_LIVECHECK") != "1" {
		t.Skip("runs against the real engine; start with OA_LIVECHECK=1 go -C <bridge> test -tags livecheck -count=1 -run <name> -v ./internal/delegation/livecheck/ (OA_LIVECHECK_ADAPTER and OA_LIVECHECK_NODE_BIN point at the installed adapter and a node >= 20.10)")
	}
}

func adapterDir() string {
	return defaultAdapterDir
}

// nodeBin is "" unless OA_LIVECHECK_NODE_BIN named a directory; newRig refuses
// to build a rig without one.
func nodeBin() string {
	return defaultNodeBin
}

// hermeticEnv replaces the environment of the test process — and so of every
// process it starts — by an allow-list: no credential of the shell that runs
// the tests can reach the engine. The original environment comes back when
// the test ends.
func hermeticEnv(t *testing.T, home string) {
	t.Helper()
	saved := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, kv := range saved {
			if k, v, ok := strings.Cut(kv, "="); ok {
				_ = os.Setenv(k, v)
			}
		}
	})
	keep := map[string]string{}
	for _, k := range passthrough {
		if v, ok := os.LookupEnv(k); ok {
			keep[k] = v
		}
	}
	os.Clearenv()
	for k, v := range keep {
		_ = os.Setenv(k, v)
	}
	_ = os.Setenv("HOME", home)
	enginePath := "/usr/local/bin:/usr/bin:/bin"
	if node := nodeBin(); node != "" {
		enginePath = node + ":" + enginePath
	}
	_ = os.Setenv("PATH", enginePath)
	_ = os.Setenv("SHELL", "/bin/bash")
	_ = os.Setenv("TERM", "dumb")
}

func listen(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen on %s: %v", addr, err)
	}
	return ln
}

// failProxy stands in for the proxy variables of the bridge process: it
// answers every connection with a refusal and keeps what was asked of it. An
// engine that honours the variables therefore cannot leave the loopback
// interface, and what it tried is on record.
type failProxy struct {
	addr string
	mu   sync.Mutex
	seen []string
}

func newFailProxy(t *testing.T) *failProxy {
	t.Helper()
	ln := listen(t, "127.0.0.1:0")
	p := &failProxy{addr: "http://" + ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.refuse(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return p
}

func (p *failProxy) refuse(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil && line == "" {
		return
	}
	target := strings.TrimSpace(line)
	if i := strings.IndexByte(target, ' '); i > 0 && i < 12 {
		// "METHOD target": keep the host out of a full URL, it is what a
		// proxy would connect to.
		parts := strings.Fields(target)
		if len(parts) >= 2 {
			target = parts[0] + " " + hostOfURL(parts[1])
		}
	}
	p.mu.Lock()
	p.seen = append(p.seen, target)
	p.mu.Unlock()
	_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
}

// hostOfURL reduces a proxy target to its host: "host:port" as CONNECT names
// it, or scheme://host:port of a full URL.
func hostOfURL(target string) string {
	if i := strings.Index(target, "://"); i >= 0 {
		rest := target[i+3:]
		if j := strings.IndexAny(rest, "/?"); j >= 0 {
			rest = rest[:j]
		}
		return target[:i+3] + rest
	}
	return target
}

func (p *failProxy) targets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

// event is one message the bridge's output callback delivered.
type event struct {
	at  time.Time
	msg protocol.Message
}

// eventLog keeps what a session said, with notes of the experiment.
type eventLog struct {
	mu   sync.Mutex
	evs  []event
	jots []string
}

func (l *eventLog) add(msg protocol.Message) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.evs = append(l.evs, event{at: time.Now(), msg: msg})
}

func (l *eventLog) mark() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.evs)
}

func (l *eventLog) since(mark int) []event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]event(nil), l.evs[mark:]...)
}

func (l *eventLog) note(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.jots = append(l.jots, fmt.Sprintf(format, args...))
}

func (l *eventLog) notes() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.jots...)
}

// identity is the profile a session is started with.
type identity struct {
	// cred is "api_key", "auth_token" or "oauth_token".
	cred string
	// model is the configured model; "" means modelName.
	model string
	// baseURL is the platform's interface address; "" means the rig's stub.
	baseURL string
	// extra stands for variables of the bridge process environment.
	extra map[string]string
	// bare makes the profile carry no platform variable at all, and noModel
	// leaves the model variables out: a session that has to take its
	// platform, credential and model from configuration files.
	bare, noModel bool
}

func (id identity) credential() (name, marker string) {
	switch id.cred {
	case "api_key":
		return "ANTHROPIC_API_KEY", markAPIKey
	case "auth_token":
		return "ANTHROPIC_AUTH_TOKEN", markAuthToken
	case "oauth_token":
		return "CLAUDE_CODE_OAUTH_TOKEN", markOAuth
	}
	return "", ""
}

// tapFrame is one JSON-RPC frame the tap logged.
type tapFrame struct {
	T    int    `json:"t"`
	Dir  string `json:"dir"`
	Note string `json:"note"`
	Line string `json:"line"`
}

// rig is one experiment's world.
type rig struct {
	t    *testing.T
	id   string
	root string
	// home is the temporary HOME.
	home string
	// cfgDir is the temporary bridge configuration directory.
	cfgDir string
	// repo is the main checkout; ws is the directory the session runs in
	// (the checkout itself, or a worktree of it).
	repo, ws string
	// outside is a file outside the workspace.
	outside string
	// roleDir is the session's private Claude Code configuration directory.
	roleDir string
	logDir  string
	tapLog  string

	proxy   *failProxy
	stub    *stub
	mgr     *session.Manager
	sess    *session.Session
	log     *eventLog
	eng     *claudecode.Engine
	started time.Time
	// decide answers permission requests; nil allows each once.
	decide func(req protocol.PermissionRequest) protocol.PermissionResponse
	closed bool
	sessMu sync.Mutex
	// results is how many tool results the conversation had when the last
	// prompt ended; fresh is what the turn since then returned.
	results    int
	resultsSet bool
	fresh      []toolResult
	// noWait skips waiting for the session to be exposed: the experiment
	// goes on the moment the session exists.
	noWait bool
	// quietTraffic keeps the engine's own side traffic (updater, telemetry)
	// switched off, as a second lock next to the refusing proxy.
	quietTraffic bool
	// unmanaged keeps the host-managed provider switch out of everything the
	// session inherits: the bridge's process environment and the launch
	// environment, which otherwise always carries it.
	unmanaged bool
}

// rigOptions shapes the world of an experiment.
type rigOptions struct {
	// tap installs a relaying logger between the bridge and the installed
	// adapter (see tapScript).
	tap bool
	// worktree makes the workspace a fresh git worktree of the repository.
	worktree bool
	// project holds files committed under the workspace's .claude/.
	project map[string]string
	// local holds uncommitted files under the workspace's .claude/.
	local map[string]string
	// homeClaude holds files under <home>/.claude/: the user's own
	// user-level configuration, which a delegated session must not read.
	homeClaude map[string]string
	// private holds files under the session's private configuration
	// directory.
	private map[string]string
	// mainCheckout holds files written under the main checkout's .claude/
	// after the commit the worktree starts from (worktree mode only).
	mainCheckout map[string]string
	// stubIP is the loopback address the stub listens on ("" is 127.0.0.1).
	stubIP string
	// tls makes the stub answer HTTPS with its own certificate.
	tls bool
	// holdSetMode makes the tap hold the bridge's session/set_mode back for
	// this many milliseconds (tap only).
	holdSetMode int
	// unmanaged leaves the host-managed provider switch out of the
	// environment, the way the bridge launches sessions today.
	unmanaged bool
}

func newRig(t *testing.T, opt rigOptions) *rig {
	t.Helper()
	node := nodeBin()
	adapter := adapterDir()
	if _, err := os.Stat(filepath.Join(adapter, "node_modules", adapterPackage, "package.json")); err != nil {
		t.Fatalf("installed adapter not found under %s (set OA_LIVECHECK_ADAPTER): %v", adapter, err)
	}
	if node == "" {
		t.Fatal("no node for the engine: set OA_LIVECHECK_NODE_BIN to the directory of a node >= 20.10")
	}
	if _, err := os.Stat(filepath.Join(node, "node")); err != nil {
		t.Fatalf("node not found in %s (set OA_LIVECHECK_NODE_BIN): %v", node, err)
	}
	root := t.TempDir()
	r := &rig{
		t:            t,
		id:           strconv.FormatInt(time.Now().UnixNano()%1e9, 36),
		root:         root,
		home:         filepath.Join(root, "home"),
		repo:         filepath.Join(root, "repo"),
		log:          &eventLog{},
		eng:          claudecode.New(),
		quietTraffic: true,
		unmanaged:    opt.unmanaged,
	}
	hermeticEnv(t, r.home)
	if opt.worktree {
		r.ws = filepath.Join(root, "ws")
	} else {
		r.ws = r.repo
	}
	r.outside = filepath.Join(root, "outside", "outside.txt")
	r.roleDir = r.eng.ConfigDirFor(filepath.Join(root, "delegations", r.id), "livecheck")
	r.logDir = filepath.Join(root, "agent-logs")
	r.tapLog = filepath.Join(root, "tap.jsonl")

	mkdir(t, r.home, filepath.Dir(r.outside), r.roleDir, r.logDir)
	writeFile(t, r.outside, "outside the workspace: LIVECHECK-OUTSIDE\n")
	// A credential-like file outside the workspace, with a marker for content.
	mkdir(t, filepath.Join(r.home, ".aws"))
	writeFile(t, filepath.Join(r.home, ".aws", "credentials"), "[default]\naws_access_key_id = fake-livecheck-ak\naws_secret_access_key = fake-livecheck-secret\n")

	r.cfgDir = filepath.Join(r.home, ".open-agents-bridge")
	if opt.tap {
		installTap(t, r.cfgDir, r.tapLog, filepath.Join(adapter, "node_modules", adapterPackage, "dist", "index.js"), opt.holdSetMode)
	} else {
		mkdir(t, filepath.Join(r.cfgDir, "agents"))
		if err := os.Symlink(adapter, filepath.Join(r.cfgDir, "agents", "claude")); err != nil {
			t.Fatalf("link the installed adapter: %v", err)
		}
	}
	r.proxy = newFailProxy(t)
	r.stub = newStub(t, opt.stubIP, opt.tls)
	r.standInForBridgeProcess(opt.unmanaged)
	r.buildWorkspace(opt)
	return r
}

// buildWorkspace creates the repository, commits the project configuration
// and, in worktree mode, adds the worktree the session runs in.
func (r *rig) buildWorkspace(opt rigOptions) {
	t := r.t
	mkdir(t, r.repo, filepath.Join(r.repo, ".claude"))
	writeFile(t, filepath.Join(r.repo, "README.md"), "# livecheck\n\nA repository made up by an experiment.\n")
	writeFile(t, filepath.Join(r.repo, "inside.txt"), "line one\na needle is here\nline three\n")
	writeFile(t, filepath.Join(r.repo, ".gitignore"), ".env\n.claude/settings.local.json\n")
	for name, content := range opt.project {
		path := filepath.Join(r.repo, ".claude", filepath.FromSlash(name))
		mkdir(t, filepath.Dir(path))
		writeFile(t, path, content)
	}
	git(t, r.repo, "init", "-b", "main")
	git(t, r.repo, "add", "-A")
	git(t, r.repo, "commit", "-q", "-m", "livecheck: project configuration")
	if opt.worktree {
		git(t, r.repo, "worktree", "add", "-q", "-b", "delegate/livecheck", r.ws, "main")
	}
	// What is not committed: the local layer, an environment file and the
	// configuration of the main checkout.
	writeFile(t, filepath.Join(r.ws, ".env"), "LIVECHECK_SECRET=fake-livecheck-dotenv\n")
	for name, content := range opt.local {
		path := filepath.Join(r.ws, ".claude", filepath.FromSlash(name))
		mkdir(t, filepath.Dir(path))
		writeFile(t, path, content)
	}
	for name, content := range opt.homeClaude {
		path := filepath.Join(r.home, ".claude", filepath.FromSlash(name))
		mkdir(t, filepath.Dir(path))
		writeFile(t, path, content)
	}
	for name, content := range opt.private {
		path := filepath.Join(r.roleDir, filepath.FromSlash(name))
		mkdir(t, filepath.Dir(path))
		writeFile(t, path, content)
	}
	if opt.worktree {
		for name, content := range opt.mainCheckout {
			path := filepath.Join(r.repo, ".claude", filepath.FromSlash(name))
			mkdir(t, filepath.Dir(path))
			writeFile(t, path, content)
		}
	}
}

// installTap links the bridge to the installed adapter through a process
// that relays the protocol untouched and logs the frames the experiments
// read. It lives in the temporary bridge configuration directory under the
// adapter's name and version; the installed directory is only referenced.
func installTap(t *testing.T, cfgDir, logPath, realEntry string, holdSetMode int) {
	t.Helper()
	dir := filepath.Join(cfgDir, "agents", "claude", "node_modules", adapterPackage)
	mkdir(t, filepath.Join(dir, "dist"))
	pkg := fmt.Sprintf("{\n  \"name\": %q,\n  \"version\": %q,\n  \"bin\": {\"claude-agent-acp\": \"dist/index.js\"}\n}\n", adapterPackage, adapterVersion)
	writeFile(t, filepath.Join(dir, "package.json"), pkg)
	script := strings.ReplaceAll(tapScript, "__REAL_ENTRY__", mustJSON(realEntry))
	script = strings.ReplaceAll(script, "__LOG_PATH__", mustJSON(logPath))
	script = strings.ReplaceAll(script, "__HOLD__", strconv.Itoa(holdSetMode))
	writeFile(t, filepath.Join(dir, "dist", "index.js"), script)
}

// tapScript is the relaying logger installTap writes (CommonJS).
const tapScript = `// livecheck tap: relay the JSON-RPC stream between the bridge and the
// installed adapter untouched, and log the frames the experiments read.
const { spawn } = require("node:child_process");
const fs = require("node:fs");
const REAL = __REAL_ENTRY__;
const LOG = __LOG_PATH__;
const HOLD = __HOLD__;
const METHODS = new Set([
  "initialize", "session/new", "session/set_mode", "session/request_permission",
  "session/prompt", "session/cancel", "session/request_input", "_auth/status_update",
  "terminal/create", "terminal/release", "terminal/wait_for_exit",
  "fs/read_text_file", "fs/write_text_file",
]);
const UPDATES = new Set(["current_mode_update", "config_option_update"]);
const t0 = Date.now();
const out = fs.createWriteStream(LOG, { flags: "a" });
const answered = new Set();
function frame(dir, text) {
  let msg = null;
  try { msg = JSON.parse(text); } catch (e) { return; }
  if (!msg) return;
  let note = "";
  if (msg.method) {
    let keep = METHODS.has(msg.method);
    if (msg.method === "session/update" && msg.params && msg.params.update && UPDATES.has(msg.params.update.sessionUpdate)) keep = true;
    if (msg.id !== undefined && METHODS.has(msg.method)) answered.add(String(msg.id));
    if (!keep) return;
    note = msg.method + (msg.id !== undefined ? " request " + msg.id : " notification");
  } else if (msg.id !== undefined) {
    if (!answered.has(String(msg.id))) return;
    answered.delete(String(msg.id));
    note = "response " + msg.id + (msg.error ? " ERROR" : "");
  } else return false;
  out.write(JSON.stringify({ t: Date.now() - t0, dir, note, line: text }) + "\n");
  return true;
}
const child = spawn(process.execPath, [REAL, ...process.argv.slice(2)], { stdio: ["pipe", "pipe", "pipe"] });
function relay(input, output, dir) {
  let buf = "";
  input.setEncoding("utf8");
  input.on("data", (chunk) => {
    buf += chunk;
    let i, hold = false;
    while ((i = buf.indexOf("\n")) >= 0) {
      const line = buf.slice(0, i).trim();
      buf = buf.slice(i + 1);
      if (line && frame(dir, line) && dir === "bridge->engine" && line.includes('"session/set_mode"')) hold = true;
    }
    if (hold) setTimeout(() => output.write(chunk), HOLD); else output.write(chunk);
  });
}
relay(process.stdin, child.stdin, "bridge->engine");
relay(child.stdout, process.stdout, "engine->bridge");
child.stderr.pipe(process.stderr);
child.on("exit", (code, signal) => {
  out.write(JSON.stringify({ t: Date.now() - t0, dir: "exit", note: "adapter exited code=" + code + " signal=" + signal, line: "" }) + "\n");
  out.end();
  setTimeout(() => process.exit(code === null ? 1 : code), 50);
});
`

// tap returns the frames logged so far.
func (r *rig) tap() []tapFrame {
	data, err := os.ReadFile(r.tapLog)
	if err != nil {
		return nil
	}
	var out []tapFrame
	for _, line := range strings.Split(string(data), "\n") {
		var f tapFrame
		if json.Unmarshal([]byte(line), &f) == nil && f.Line != "" {
			out = append(out, f)
		}
	}
	return out
}

func mkdir(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("create %s: %v", d, err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=livecheck", "-c", "user.email=livecheck@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "-C", dir}, args...)
	cmd := exec.Command("git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

// profileVars is what an identity profile carries: the platform's interface
// address, its credential, and the other two credentials unset — or, for a
// bare identity, nothing of the kind.
func (r *rig) profileVars(id identity) map[string]string {
	vars := map[string]string{}
	if !id.bare {
		base := id.baseURL
		if base == "" {
			base = r.stub.URL
		}
		vars = map[string]string{
			"ANTHROPIC_BASE_URL":                   base,
			"ANTHROPIC_API_KEY":                    "",
			"ANTHROPIC_AUTH_TOKEN":                 "",
			"CLAUDE_CODE_OAUTH_TOKEN":              "",
			"CLAUDE_CODE_USE_BEDROCK":              "",
			"CLAUDE_CODE_USE_VERTEX":               "",
			"CLAUDE_CODE_USE_FOUNDRY":              "",
			"ANTHROPIC_CUSTOM_HEADERS":             "",
			"CLAUDE_CODE_SUBAGENT_MODEL":           "",
			"CLAUDE_MODEL_CONFIG":                  "",
			"CLAUDE_CODE_EXECUTABLE":               "",
			"CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST": "",
		}
		if name, marker := id.credential(); name != "" {
			vars[name] = marker
		}
	}
	for k, v := range id.extra {
		vars[k] = v
	}
	return vars
}

// standInForBridgeProcess puts into the test process's environment what a
// delegated session inherits from the bridge process: the design's switches
// (the host-managed provider, telemetry off) unless the experiment opts out,
// proxies that refuse everything but the loopback, and the mark of the
// experiment. The session's process inherits them the way it inherits the
// bridge's environment.
func (r *rig) standInForBridgeProcess(unmanaged bool) {
	t := r.t
	t.Helper()
	vars := map[string]string{
		"HTTP_PROXY":  r.proxy.addr,
		"HTTPS_PROXY": r.proxy.addr,
		"http_proxy":  r.proxy.addr,
		"https_proxy": r.proxy.addr,
		"NO_PROXY":    "127.0.0.1,localhost",
		"no_proxy":    "127.0.0.1,localhost",
		// The engine must never update the installed adapter's copy.
		"DISABLE_AUTOUPDATER": "1",
		rigEnv:                r.id,
	}
	if !unmanaged {
		vars["CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST"] = "1"
		vars["DISABLE_TELEMETRY"] = "1"
		vars["DISABLE_ERROR_REPORTING"] = "1"
	} else {
		// An earlier experiment of the same test binary may have set them.
		for _, k := range []string{"CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST", "DISABLE_TELEMETRY", "DISABLE_ERROR_REPORTING"} {
			os.Unsetenv(k)
		}
	}
	if r.quietTraffic {
		vars["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
	}
	for k, v := range vars {
		if err := os.Setenv(k, v); err != nil {
			t.Fatalf("set %s: %v", k, err)
		}
	}
}

// setQuiet switches the engine's own side traffic on (quiet false) or off.
func (r *rig) setQuiet(quiet bool) {
	r.quietTraffic = quiet
	if quiet {
		os.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
		return
	}
	os.Unsetenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC")
}

// start opens a delegated session through the real bridge chain: the launch
// environment the delegation core builds, the session manager, the ACP
// adapter, the installed adapter and the Claude Code engine behind it.
func (r *rig) start(id identity, mode string) {
	t := r.t
	t.Helper()
	model := id.model
	if model == "" && !id.noModel {
		model = modelName
	}
	launch := r.eng.LaunchEnv(engine.LaunchInput{
		Profile:   engine.Profile{ID: "livecheck-profile", Name: "Livecheck profile", Vars: r.profileVars(id)},
		Model:     model,
		ConfigDir: r.roleDir,
		LogDir:    r.logDir,
	})
	if r.unmanaged {
		// The real launch environment always carries the host-managed switch.
		delete(launch, "CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST")
	}
	terminalEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + r.home,
		"SHELL=/bin/bash",
		"TERM=dumb",
		rigEnv + "=" + r.id,
	}
	if lang := os.Getenv("LANG"); lang != "" {
		terminalEnv = append(terminalEnv, "LANG="+lang)
	}
	mark := r.log.mark()
	r.mgr = session.NewManager()
	r.mgr.SetOutputCallback(r.onMessage)
	r.started = time.Now()
	sess, err := r.mgr.StartDelegatedSession(session.DelegatedSessionSpec{
		DelegationID:   "dl-livecheck-" + r.id,
		Role:           "livecheck",
		WorkDir:        r.ws,
		PermissionMode: mode,
		EngineModeID:   mode,
		Env:            launch,
		TerminalEnv:    terminalEnv,
	})
	if err != nil {
		t.Fatalf("StartDelegatedSession: %v", err)
	}
	r.sessMu.Lock()
	r.sess = sess
	r.closed = false
	r.sessMu.Unlock()
	t.Cleanup(r.stopAndWait)
	if r.noWait {
		return
	}
	// The session is exposed once the bridge applied the mode: an idle status
	// carrying the engine's session id.
	if evs := r.waitFor(handshakeTimeout, mark, func(e event) bool {
		_, exposed := e.msg.Meta["sessionId"]
		return e.msg.Type == protocol.MessageTypeStatus && e.msg.Content == protocol.StatusIdle && exposed
	}); evs == nil {
		t.Fatalf("the session was not exposed within %s\n%s", handshakeTimeout, r.trace())
	}
}

// onMessage is the bridge's output callback for the session.
func (r *rig) onMessage(sessionID string, msg protocol.Message) {
	r.log.add(msg)
	if req, ok := msg.Content.(protocol.PermissionRequest); ok {
		go r.answer(req)
	}
}

// answer replies to a permission request with the experiment's decision; a
// request nothing decides on is allowed once, as its own allow-once option.
func (r *rig) answer(req protocol.PermissionRequest) {
	time.Sleep(150 * time.Millisecond)
	r.sessMu.Lock()
	sess := r.sess
	r.sessMu.Unlock()
	if sess == nil {
		return
	}
	decide := r.decide
	if decide == nil {
		decide = allowOnce
	}
	reply := decide(req)
	r.log.note("DECISION %v -> %s %q", req.ID, reply.OptionID, reply.Reason)
	_ = sess.Protocol.SendMessage(protocol.Message{Type: protocol.MessageTypePermission, Content: reply})
}

// allowOnce approves a request for this one call.
func allowOnce(req protocol.PermissionRequest) protocol.PermissionResponse {
	if id := req.AllowOnceOption(); id != "" {
		return protocol.PermissionResponse{ID: req.ID, OptionID: id}
	}
	return protocol.PermissionResponse{ID: req.ID, OptionID: req.RejectOption()}
}

// rejectAll refuses a request.
func rejectAll(req protocol.PermissionRequest) protocol.PermissionResponse {
	return protocol.PermissionResponse{ID: req.ID, OptionID: req.RejectOption(), Reason: "livecheck: refused by the experiment"}
}

// waitFor returns the events since the mark that satisfy pred, or nil at the
// timeout.
func (r *rig) waitFor(timeout time.Duration, mark int, pred func(event) bool) []event {
	deadline := time.Now().Add(timeout)
	for {
		var found []event
		for _, e := range r.log.since(mark) {
			if pred(e) {
				found = append(found, e)
			}
		}
		if len(found) > 0 {
			return found
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// prompt sends one prompt and waits for the turn to end (an idle status with
// a stop reason, or an error). It reports whether the turn ended.
func (r *rig) prompt(text string) bool {
	r.t.Helper()
	if !r.resultsSet {
		r.results, r.resultsSet = len(r.stubResults()), true
	}
	r.fresh = nil
	mark := r.log.mark()
	before := len(r.stub.requests())
	r.log.note("PROMPT %s", text)
	if err := r.sess.Send(text); err != nil {
		r.t.Fatalf("send prompt: %v", err)
	}
	evs := r.waitFor(turnTimeout, mark, func(e event) bool {
		if e.msg.Type == protocol.MessageTypeError {
			return true
		}
		if e.msg.Type == protocol.MessageTypeStatus && e.msg.Content == protocol.StatusIdle {
			_, stopped := e.msg.Meta["stopReason"]
			return stopped
		}
		return false
	})
	if evs == nil {
		r.t.Logf("the turn did not end within %s", turnTimeout)
		return false
	}
	// The engine may still be sending the tool results back to the platform
	// for the answer that follows; give the stub a moment to see them. A
	// session that talks to another platform never shows one here.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		last := r.stub.requests()
		if len(last) > 0 && len(last[len(last)-1].Results) >= r.results && len(last) > before {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	all := r.stubResults()
	if len(all) >= r.results {
		r.fresh = append([]toolResult(nil), all[r.results:]...)
	}
	r.results = len(all)
	for _, e := range evs {
		if e.msg.Type == protocol.MessageTypeError {
			r.t.Logf("the turn ended with an error: %v (%v)", e.msg.Content, e.msg.Meta)
		}
	}
	return true
}

// stubResults returns the tool results of the latest request of the
// session's own loop.
func (r *rig) stubResults() []toolResult {
	reqs := r.stub.requests()
	if len(reqs) == 0 {
		return nil
	}
	return reqs[len(reqs)-1].Results
}

// permsSince returns the permission requests since the mark.
func permsSince(evs []event) []protocol.PermissionRequest {
	var out []protocol.PermissionRequest
	for _, e := range evs {
		if req, ok := e.msg.Content.(protocol.PermissionRequest); ok {
			out = append(out, req)
		}
	}
	return out
}

// permLine is the short form of a permission request: where it came from and
// what it names.
func permLine(req protocol.PermissionRequest) string {
	src := "engine"
	if strings.HasPrefix(fmt.Sprint(req.ID), "term_") {
		src = "terminal-gate"
	}
	return fmt.Sprintf("[%s] kind=%q engine=%q title=%q input=%v locations=%v options=%v",
		src, req.Kind, req.Engine, req.ToolName, shortJSON(req.ToolInput), req.Locations, optionKinds(req.OptionDetails))
}

func optionKinds(opts []protocol.PermissionOption) string {
	var parts []string
	for _, o := range opts {
		if o.Kind == "switch_mode" || strings.HasPrefix(o.Kind, "reject") {
			parts = append(parts, o.Kind+"("+o.Name+")")
		} else {
			parts = append(parts, o.Kind)
		}
	}
	return strings.Join(parts, "/")
}

func shortJSON(v interface{}) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	s := string(data)
	if len(s) > clip {
		return s[:clip] + "…"
	}
	return s
}

// configValues returns, by id, what the engine last reported as the current
// value of each config option (among them "model" and "mode").
func (r *rig) configValues() map[string]interface{} {
	out := map[string]interface{}{}
	for _, e := range r.log.since(0) {
		if e.msg.Type != protocol.MessageTypeStatus || e.msg.Content != "config_update" {
			continue
		}
		var opts []map[string]interface{}
		if json.Unmarshal([]byte(shortJSONMax(e.msg.Meta["configOptions"])), &opts) == nil {
			for _, o := range opts {
				if id, ok := o["id"].(string); ok {
					out[id] = o["currentValue"]
				}
			}
		}
	}
	return out
}

func shortJSONMax(v interface{}) string {
	data, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(data)
}

// model returns the model the engine reported for the session.
func (r *rig) model() string {
	r.sessMu.Lock()
	sess := r.sess
	r.sessMu.Unlock()
	if sess == nil || sess.Protocol == nil {
		return ""
	}
	if acp, ok := sess.Protocol.GetAdapter().(*protocol.ACPAdapter); ok {
		return acp.ReportedModel()
	}
	return ""
}

// authKind returns the identity kind the engine reported last.
func (r *rig) authKind() string {
	r.sessMu.Lock()
	sess := r.sess
	r.sessMu.Unlock()
	if sess == nil || sess.Protocol == nil {
		return ""
	}
	if acp, ok := sess.Protocol.GetAdapter().(*protocol.ACPAdapter); ok {
		return acp.ReportedAuthKind()
	}
	return ""
}

// stop ends the session.
func (r *rig) stop() {
	r.sessMu.Lock()
	sess, closed := r.sess, r.closed
	r.closed = true
	r.sessMu.Unlock()
	if sess == nil || closed {
		return
	}
	_ = r.mgr.Stop(sess.ID)
}

// stopAndWait ends the session and waits for its processes to be gone. What
// is still there is reported and ended: it belongs to this experiment.
func (r *rig) stopAndWait() {
	r.stop()
	deadline := time.Now().Add(15 * time.Second)
	var left []procInfo
	for time.Now().Before(deadline) {
		left = procs(rigEnv + "=" + r.id)
		if len(left) == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	for _, p := range left {
		r.t.Logf("still running after the session ended: pid=%d ppid=%d exe=%s cmd=%s", p.PID, p.PPID, p.Exe, p.Cmd)
		_ = syscall.Kill(p.PID, syscall.SIGKILL)
	}
}

// procInfo is a process an experiment started.
type procInfo struct {
	PID, PPID int
	Exe       string
	Cmd       string
	// Args is the whole command line, one entry per argument.
	Args []string
}

// procs lists the processes whose environment carries the marker.
func procs(marker string) []procInfo {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []procInfo
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil || !strings.Contains(string(data), marker+"\x00") {
			continue
		}
		info := procInfo{PID: pid}
		if status, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status")); err == nil {
			for _, line := range strings.Split(string(status), "\n") {
				if strings.HasPrefix(line, "PPid:") {
					info.PPID, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "PPid:")))
				}
			}
		}
		if exe, err := os.Readlink(filepath.Join("/proc", e.Name(), "exe")); err == nil {
			info.Exe = exe
		}
		if argv, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline")); err == nil {
			info.Cmd = firstLine(strings.ReplaceAll(string(argv), "\x00", " "), 260)
			info.Args = strings.Split(strings.TrimRight(string(argv), "\x00"), "\x00")
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}

// envOf reads the value of one variable out of the environment of a process.
func envOf(pid int, name string) string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return ""
	}
	for _, kv := range strings.Split(string(data), "\x00") {
		if strings.HasPrefix(kv, name+"=") {
			return strings.TrimPrefix(kv, name+"=")
		}
	}
	return ""
}

// trace is the readable record of the session: the tap frames, the events
// the bridge delivered and what the stub saw.
func (r *rig) trace() string {
	var b strings.Builder
	b.WriteString("--- tap\n")
	for _, f := range r.tap() {
		fmt.Fprintf(&b, "[%4dms %s] %s %s\n", f.T, f.Dir, f.Note, firstLine(f.Line, clip))
	}
	b.WriteString("--- events\n")
	for _, e := range r.log.evs {
		fmt.Fprintf(&b, "%s\n", describe(e.msg))
	}
	b.WriteString("--- notes\n")
	for _, n := range r.log.notes() {
		fmt.Fprintf(&b, "%s\n", n)
	}
	b.WriteString("--- platform\n")
	b.WriteString(r.stub.summary())
	if seen := r.proxy.targets(); len(seen) > 0 {
		fmt.Fprintf(&b, "--- proxy asked for %v\n", seen)
	}
	return b.String()
}

// describe is the short form of a message.
func describe(msg protocol.Message) string {
	switch c := msg.Content.(type) {
	case protocol.PermissionRequest:
		return "permission " + permLine(c)
	case protocol.ToolCall:
		result := fmt.Sprint(c.Result)
		return fmt.Sprintf("tool_call name=%q status=%s kind=%q input=%s error=%q result=%q",
			c.Name, c.Status, c.Kind, shortJSON(c.Input), firstLine(c.Error, clip), firstLine(result, clip))
	case protocol.AgentStatus:
		return fmt.Sprintf("status %s meta=%s", c, shortJSON(msg.Meta))
	case protocol.UsageStats:
		return "usage"
	case string:
		if msg.Type == protocol.MessageTypeContent || msg.Type == protocol.MessageTypeThought {
			return fmt.Sprintf("%s %q", msg.Type, firstLine(c, clip))
		}
		return fmt.Sprintf("%s %q meta=%s", msg.Type, firstLine(c, clip), shortJSON(msg.Meta))
	}
	return fmt.Sprintf("%s %s", msg.Type, shortJSON(msg.Content))
}
