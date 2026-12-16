// Package policy is the local permission policy of a delegated session
// (design D11 and D12): the answer the bridge gives to one permission request
// of the implementer, reviewer or acceptor role. Decide is pure — it reads
// nothing but its arguments and the symlinks of the file system — so every
// request can be judged, and tested, on its own.
package policy

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// Presets of the implementer permission (the cloud setting "implementerPermission").
const (
	Standard = "standard"
	Readonly = "readonly"
)

// Decision is the answer the bridge gives one permission request of a
// delegated session.
type Decision struct {
	OptionID string // the engine's own option id to select ("" when the request offers none: the caller then drops the request and the round fails closed)
	Allow    bool
	Reason   string // the denial text for the record and the event line
}

// The three denials the spec words itself. A refused command gets its reason
// written into the command output, so the executor reads them and knows what
// to do instead.
const (
	ReasonCommit  = "提交由主会话负责"
	ReasonDelete  = "没有删除权限，需要删除请写进报告"
	ReasonInstall = "把需要的依赖写进报告，由主会话来装"
)

// One plain reason per rule class.
const (
	reasonParse      = "命令无法解析，换一种更直接的写法：只写简单命令，可以用 ; && || | 和 2>&1 连接"
	reasonExpand     = "命令里有 $ 变量或反引号（如 $?、$HOME、$(...)），委托会话不展开它们：去掉这部分、只写命令本身再跑；退出码看工具返回的结果"
	reasonCompound   = "命令里有子 shell、花括号、后台 & 或 if/for/while 这类结构，委托会话不接受：拆成几条简单命令分别跑"
	reasonGlob       = "命令里有通配符（* ? [）：只有只读白名单工具的参数能用未加引号的通配符，且第一个通配符前的前缀要落在工作区内；重定向目标和其他命令写出具体的文件或目录名"
	reasonNoCommand  = "拿不到命令内容，无法判断"
	reasonNotListed  = "命令不在允许清单里"
	reasonFlag       = "命令带了不允许的参数"
	reasonPath       = "路径在工作区之外"
	reasonNetwork    = "需要联网的操作不允许"
	reasonSubagent   = "不能用子代理"
	reasonPrivilege  = "不允许提权"
	reasonCredential = "不能读凭据类路径"
	reasonMCP        = "不能用 MCP 工具"
	reasonOther      = "这类操作不在委托会话的权限内"
	reasonQuestion   = "不能向人提问，拿不准的地方写进报告"
	reasonReadonly   = "只读权限，不能修改文件"
	reasonNoPath     = "请求没有带文件路径，无法判断"
	reasonNoOption   = "请求没有“仅此一次”的放行选项"
	reasonNoScript   = "后面要跟工作区里的脚本或验证类的子命令/目标（如 npm run test、go test、make test）"
	reasonNoCD       = "不能切换目录，请用参数指定子目录（如 git -C、npm -w、cargo --manifest-path）"
	reasonInPlace    = "这类只读工具不能带写文件的参数（如 sed -i、sort -o），改文件请用编辑工具"
	reasonNoContext  = "拿不到工作区或主目录，无法判断路径"
	reasonOpaque     = "eval、exec、source、sh -c 这类命令看不到里面跑的是什么，换一种更直接的写法"
	reasonAssign     = "命令前面不能带环境变量赋值（如 FOO=bar cmd），请去掉后再试"
	reasonGitState   = "改动 git 状态（切分支、还原、暂存、打标签等）由主会话负责，你只读仓库"
	reasonGitDir     = "仓库的 git 元数据（.git）由主会话管理，不能修改，要改请写进报告"
	reasonEngineConf = "引擎的项目配置（settings 文件、hooks 目录、.mcp.json）决定委托会话自己的权限与身份，不能由委托会话修改；要改请写进报告，由主会话来改"
	reasonEnv        = "不能读取进程的环境变量（里面可能有凭据）"
	reasonNeverEnds  = "这类命令不会自己结束（如 tail -f），请一次性读取文件"
)

// HomeDir returns the user's home directory and BridgeConfigDir the bridge's
// configuration directory, both "" when unknown. They are variables so that
// tests replace them: Decide itself reads no environment, and a test must not
// depend on the real directories.
var (
	HomeDir         = defaultHomeDir
	BridgeConfigDir = defaultBridgeConfigDir
)

// defaultHomeDir is the home directory, "" when unknown.
func defaultHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// defaultBridgeConfigDir mirrors the bridge's own ConfigDir.
func defaultBridgeConfigDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("APPDATA"), "open-agents-bridge")
	}
	home := defaultHomeDir()
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".open-agents-bridge")
}

// Decide applies the local policy to one permission request. workspace is the
// absolute path of the delegation workspace; preset is Standard or Readonly
// (anything else is treated as Readonly — fail closed).
//
// How a request is answered:
//
//   - Allowed: the id of the engine's own allow_once option. allow_always is
//     never chosen — the engine would keep the rule for the rest of the
//     session and the bridge would not see those requests again (D10).
//   - Refused: the id of the engine's own reject option, and the reason. A
//     request that offers reject_always as its only refusal is refused with
//     it: a rule the engine keeps is a kept refusal, which fails closed.
//   - No usable option: OptionID is empty and the caller fails the round
//     closed. A reject option whose id merely looks like an approval ("allow",
//     "approve") counts as unusable: the bridge's terminal gate decides by
//     that pattern and would run the command.
func Decide(req protocol.PermissionRequest, workspace, preset string) Decision {
	return DecideIn(req, Scope{Root: workspace}, preset)
}

// Scope is what a delegated session's rules are judged against. Root is the
// boundary: nothing outside it is written. Cwd is the directory the session
// runs in, which relative paths are taken from; empty, it is Root. Repos are
// the worktrees below Root whose .git and engine configuration are reserved;
// empty, Root alone is one. A project delegation with sibling repositories
// (ADR 0005) has its root above the main worktree, which is the Cwd.
type Scope struct {
	Root  string
	Cwd   string
	Repos []string
}

// DecideIn is Decide for a scope.
func DecideIn(req protocol.PermissionRequest, scope Scope, preset string) Decision {
	// An engine may spell its kind with capitals; the comparison takes the
	// lower-cased form.
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if hasToolLabel(req, "mcp__") {
		return refuse(req, reasonMCP)
	}
	if kind == "execute" || strings.EqualFold(strings.TrimSpace(req.ToolName), "execute_bash") {
		return decideCommand(req, scope)
	}
	rc, err := newScopeContext(scope)
	if err != nil {
		return refuse(req, reasonNoContext)
	}
	paths := requestPaths(req)
	switch kind {
	case "edit":
		// Reviewer and acceptor change nothing; an unknown preset reads as
		// read-only.
		if preset != Standard {
			return refuse(req, reasonReadonly)
		}
		return judgeInside(req, paths, rc)
	case "read":
		for _, p := range paths {
			if rc.credentialPath(p) {
				return refuse(req, reasonCredential)
			}
		}
		if len(paths) == 0 {
			return refuse(req, reasonNoPath)
		}
		return approve(req)
	default:
		// Network, sub-agents, questions, leaving plan mode, `other`, no kind.
		return refuse(req, reasonForOtherKind(req))
	}
}

// decideCommand applies the command rules to the terminal gate of a delegated
// session. The rules do not depend on the preset: a read-only role may run
// what the implementer may run.
func decideCommand(req protocol.PermissionRequest, scope Scope) Decision {
	rc, err := newScopeContext(scope)
	if err != nil {
		return refuse(req, reasonNoContext)
	}
	command := ""
	for _, key := range []string{"command", "cmd", "script"} {
		if s, ok := req.ToolInput[key].(string); ok {
			command = s
			break
		}
	}
	if command == "" {
		return refuse(req, reasonNoCommand)
	}
	if reason := rc.judgeCommand(command); reason != "" {
		return refuse(req, reason)
	}
	return approve(req)
}

// judgeInside allows an edit when every path it names lies inside the
// workspace, following symlinks, and is not one of the paths in it that a
// delegated session must not write. A request that names no path cannot be
// judged and is refused.
func judgeInside(req protocol.PermissionRequest, paths []string, rc *ruleContext) Decision {
	if len(paths) == 0 {
		return refuse(req, reasonNoPath)
	}
	for _, p := range paths {
		if reason := rc.editReason(p); reason != "" {
			return refuse(req, reason)
		}
	}
	return approve(req)
}

// approve answers with the engine's allow_once option.
func approve(req protocol.PermissionRequest) Decision {
	id := req.AllowOnceOption()
	if id == "" {
		return refuse(req, reasonNoOption)
	}
	return Decision{OptionID: id, Allow: true}
}

// refuse answers with the engine's reject option.
func refuse(req protocol.PermissionRequest, reason string) Decision {
	id := req.RejectOption()
	if id != "" && looksLikeApproval(id) {
		id = ""
	}
	return Decision{OptionID: id, Allow: false, Reason: reason}
}

// looksLikeApproval is the test the bridge's terminal gate applies to an
// option id.
func looksLikeApproval(id string) bool {
	id = strings.ToLower(id)
	return strings.Contains(id, "allow") || strings.Contains(id, "approve")
}

// pathKeys are the tool input keys an engine uses for the file a request is
// about. Engines name them differently.
var pathKeys = []string{"file_path", "filePath", "path", "notebook_path", "target_file", "targetFile", "filename", "file"}

// requestPaths returns every path the request names, from its locations and
// from its tool input, each once and in order.
func requestPaths(req protocol.PermissionRequest) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, location := range req.Locations {
		add(location)
	}
	for _, key := range pathKeys {
		if p, ok := req.ToolInput[key].(string); ok {
			add(p)
		}
	}
	return out
}

// reasonForOtherKind names the class of a request that is neither an edit, a
// read nor a command. Every one of them is refused under both presets; the
// class only picks the reason the executor reads.
func reasonForOtherKind(req protocol.PermissionRequest) string {
	if strings.EqualFold(strings.TrimSpace(req.Kind), "fetch") {
		return reasonNetwork
	}
	// The engine's own name of the tool tells the class. The title the client
	// sees is prose — "Load skill: agent-review" starts no agent — so it is
	// read only for a request that names no tool.
	name := strings.ToLower(strings.TrimSpace(req.Engine))
	if name == "" {
		name = strings.ToLower(strings.TrimSpace(req.ToolName))
	}
	switch {
	case strings.Contains(name, "webfetch"), strings.Contains(name, "websearch"), strings.Contains(name, "browser"):
		return reasonNetwork
	case strings.Contains(name, "agent"), name == "task":
		return reasonSubagent
	case strings.Contains(name, "ask"), strings.Contains(name, "question"):
		return reasonQuestion
	default:
		return reasonOther
	}
}

// hasToolLabel reports whether part appears in either name a request carries
// for its tool: the title the client sees (ToolName) and the engine's own name
// for it (Engine). An ACP adapter reports the title in the one and the name in
// the other, so a rule about the tool has to read both.
func hasToolLabel(req protocol.PermissionRequest, part string) bool {
	for _, label := range []string{req.ToolName, req.Engine} {
		if strings.Contains(strings.ToLower(label), part) {
			return true
		}
	}
	return false
}

// ruleContext is what the rules of one request need: the workspace, the home
// directory and the bridge configuration directory, all resolved.
type ruleContext struct {
	workspace string   // resolved, absolute, an existing directory: the boundary
	cwd       string   // resolved; relative paths are taken from it
	repos     []string // resolved worktrees whose reserved paths are kept
	home      string   // resolved, absolute, an existing directory
	configDir string   // resolved; "" when unknown
}

var errUnresolvable = errors.New("path cannot be resolved")

// newRuleContext resolves the roots of the rules. A workspace that is not an
// absolute path to an existing directory, or an unknown home directory, is an
// error: without them no path can be judged, and every request is refused.
func newRuleContext(workspace string) (*ruleContext, error) {
	if !filepath.IsAbs(workspace) {
		return nil, errUnresolvable
	}
	rc := &ruleContext{}
	home := HomeDir()
	if home == "" || !filepath.IsAbs(home) {
		return nil, errUnresolvable
	}
	resolved, err := resolvePath(home)
	if err != nil {
		return nil, err
	}
	rc.home = resolved
	if dir := BridgeConfigDir(); filepath.IsAbs(dir) {
		if resolved, err := resolvePath(dir); err == nil {
			rc.configDir = resolved
		}
	}
	if !isDir(rc.home) {
		return nil, errUnresolvable
	}
	root, err := resolvePath(workspace)
	if err != nil || !isDir(root) {
		return nil, errUnresolvable
	}
	rc.workspace = root
	rc.cwd = root
	rc.repos = []string{root}
	return rc, nil
}

// newScopeContext is newRuleContext for a scope. A Cwd or a repository that
// does not resolve to a directory inside the root is an error.
func newScopeContext(scope Scope) (*ruleContext, error) {
	rc, err := newRuleContext(scope.Root)
	if err != nil {
		return nil, err
	}
	if scope.Cwd != "" {
		cwd, err := resolvePath(scope.Cwd)
		if err != nil || !isDir(cwd) || !within(rc.workspace, cwd) {
			return nil, errUnresolvable
		}
		rc.cwd = cwd
	}
	if len(scope.Repos) > 0 {
		rc.repos = nil
		for _, repo := range scope.Repos {
			resolved, err := resolvePath(repo)
			if err != nil || !within(rc.workspace, resolved) {
				return nil, errUnresolvable
			}
			rc.repos = append(rc.repos, resolved)
		}
	}
	return rc, nil
}

// isDir reports whether path is an existing directory.
func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// maxSymlinks bounds the symlinks one path may traverse.
const maxSymlinks = 40

var pathSeparator = string(filepath.Separator)

// resolvePath resolves an absolute path the way the kernel looks it up:
// component by component, every symlink replaced by its target, and `..`
// applied to what the components before it resolved to — never to the written
// form. `/ws/link/../x` with link → /elsewhere therefore resolves to
// /elsewhere/x, not to /ws/x. Components that do not exist yet are kept as
// written: nothing below a missing component can be a symlink. The result is
// absolute and clean.
func resolvePath(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", errUnresolvable
	}
	pending := splitComponents(p)
	current := pathSeparator
	links := 0
	for i := 0; i < len(pending); i++ {
		switch pending[i] {
		case "", ".":
			continue
		case "..":
			// current is always clean, so Dir never meets a `..` of its own.
			if current != pathSeparator {
				current = filepath.Dir(current)
			}
			continue
		}
		next := current
		if !strings.HasSuffix(next, pathSeparator) {
			next += pathSeparator
		}
		next += pending[i]
		info, err := os.Lstat(next)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return "", errUnresolvable
			}
			current = next
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			current = next
			continue
		}
		links++
		if links > maxSymlinks {
			return "", errUnresolvable
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", errUnresolvable
		}
		if filepath.IsAbs(target) {
			current = pathSeparator
		}
		// The target's components continue where the link stood.
		pending = append(splitComponents(target), pending[i+1:]...)
		i = -1
	}
	return filepath.Clean(current), nil
}

// splitComponents splits a path into its name components; separators inside
// become empty entries, which the resolver skips.
func splitComponents(p string) []string {
	if pathSeparator == "\\" {
		p = strings.ReplaceAll(p, "/", "\\")
	}
	return strings.Split(p, pathSeparator)
}

// absolute makes a written path absolute and resolved. `~` and `~/x` are the
// home directory; any other relative path is taken relative to the workspace,
// the way a terminal command sees it; `~user` is somebody else's home and is
// not resolved.
func (rc *ruleContext) absolute(p string) (string, error) {
	if p == "" {
		return "", errUnresolvable
	}
	if strings.HasPrefix(p, "~") {
		if p != "~" && !strings.HasPrefix(p, "~/") {
			return "", errUnresolvable
		}
		if rc == nil || rc.home == "" {
			return "", errUnresolvable
		}
		return resolvePath(rc.home + strings.TrimPrefix(p, "~"))
	}
	if !filepath.IsAbs(p) {
		if rc == nil || rc.cwd == "" {
			return "", errUnresolvable
		}
		// Deliberately not filepath.Join: cleaning first would turn
		// `link/..` into the workspace, whatever link points to.
		p = rc.cwd + pathSeparator + p
	}
	return resolvePath(p)
}

// within reports whether path is dir itself or lies below it.
func within(dir, path string) bool {
	if path == dir {
		return true
	}
	if dir == pathSeparator {
		return strings.HasPrefix(path, pathSeparator)
	}
	return strings.HasPrefix(path, dir+pathSeparator)
}

// inside reports whether the written path lies inside the workspace. /dev/null
// is the one path outside it that every rule accepts.
func (rc *ruleContext) inside(p string) bool {
	if p == "/dev/null" {
		return true
	}
	target, err := rc.absolute(p)
	if err != nil {
		return false
	}
	return within(rc.workspace, target)
}

// editReason is the verdict on an edit of one written path: "" when it may be
// made, the denial text otherwise.
func (rc *ruleContext) editReason(p string) string {
	target, err := rc.absolute(p)
	if err != nil || !within(rc.workspace, target) {
		return reasonPath
	}
	return rc.reservedReason(target)
}

// writeReason is the verdict on a file a command writes by name — a redirect
// target that already proved to lie inside the workspace.
func (rc *ruleContext) writeReason(p string) string {
	target, err := rc.absolute(p)
	if err != nil {
		return reasonPath
	}
	return rc.reservedReason(target)
}

// reservedReason returns what a resolved path inside the workspace is reserved
// for, "" for an ordinary path of it.
//
// Two things below the workspace are not the session's to write:
//
//   - .git, the repository's own metadata. In a linked worktree it is the file
//     that names the metadata directory; in a plain checkout it holds HEAD,
//     the references and the configuration. Writing it by hand moves references
//     and changes configuration without git — and so without the hooks that
//     keep commits and the delegate references to the main session.
//   - the project configuration of the engine: its settings files, its hooks
//     directory and .mcp.json. They carry permission rules, hooks, the
//     endpoint and model variables of the project, and the servers that add
//     tools. Every later round is a new session that reads them (D12), so a
//     session that wrote them would choose what the next one — the reviewer
//     and the acceptor among them — is allowed to do.
//
// The names are compared without regard to case: on a file system that does
// not tell .GIT from .git the one is the other.
func (rc *ruleContext) reservedReason(target string) string {
	for _, repo := range rc.repos {
		if reason := reservedIn(repo, target); reason != "" {
			return reason
		}
	}
	return ""
}

// reservedIn is reservedReason for one worktree.
func reservedIn(repo, target string) string {
	rel, ok := strings.CutPrefix(target, repo+pathSeparator)
	if !ok {
		return ""
	}
	rel = strings.ToLower(rel)
	if rel == ".git" || strings.HasPrefix(rel, ".git"+pathSeparator) {
		return reasonGitDir
	}
	base := filepath.Base(rel)
	switch {
	case filepath.Dir(rel) == ".claude" && strings.HasPrefix(base, "settings") && strings.HasSuffix(base, ".json"),
		rel == ".mcp.json",
		rel == ".claude"+pathSeparator+"hooks" || strings.HasPrefix(rel, ".claude"+pathSeparator+"hooks"+pathSeparator):
		return reasonEngineConf
	}
	return ""
}

// credentialPath reports whether the written path is on the credential list
// of D12: what a delegated session may read under no preset.
//
//   - the SSH, Amazon and Google credential directories of the user;
//   - the credential files the Claude Code engine keeps: anything whose name
//     holds "credential", the settings files at the top of its directory, and
//     the shell and session environment snapshots;
//   - the bridge configuration directory, except the workspace itself, which
//     lives below it;
//   - outside the workspace: .env* files and *.pem files.
//
// A path that cannot be resolved counts as a credential path.
func (rc *ruleContext) credentialPath(p string) bool {
	target, err := rc.absolute(p)
	if err != nil {
		return true
	}
	inWorkspace := within(rc.workspace, target)
	base := strings.ToLower(filepath.Base(target))
	if !inWorkspace && (strings.HasPrefix(base, ".env") || strings.HasSuffix(base, ".pem")) {
		return true
	}
	if rc.configDir != "" && within(rc.configDir, target) && !inWorkspace {
		return true
	}
	claudeDir := rc.home + pathSeparator + ".claude"
	if within(claudeDir, target) && claudeCredentialFile(strings.TrimPrefix(target, claudeDir+pathSeparator)) {
		return true
	}
	// The engine's account file sits next to its directory, not below it.
	if strings.HasPrefix(base, ".claude.json") && filepath.Dir(target) == rc.home {
		return true
	}
	for _, name := range []string{".ssh", ".aws", filepath.Join(".config", "gcloud")} {
		if within(rc.home+pathSeparator+name, target) {
			return true
		}
	}
	return false
}

// claudeCredentialFile reports whether rel — a path below the engine's
// configuration directory — is a credential file.
func claudeCredentialFile(rel string) bool {
	if rel == "." {
		return true
	}
	base := strings.ToLower(filepath.Base(rel))
	if strings.Contains(base, "credential") {
		return true
	}
	if filepath.Dir(rel) == "." && strings.HasPrefix(base, "settings") && strings.HasSuffix(base, ".json") {
		return true
	}
	for _, dir := range []string{"shell-snapshots", "session-env"} {
		if filepath.Dir(rel) == dir || strings.HasPrefix(filepath.Dir(rel), dir+pathSeparator) {
			return true
		}
	}
	return false
}

// CommandProblem says why the command rules refuse command in workspace, ""
// when they let it run. It is the rule a delegated session's terminal is held
// to, applied to a command the bridge runs itself (the verify command).
func CommandProblem(command, workspace string) string {
	return CommandProblemIn(command, Scope{Root: workspace})
}

// CommandProblemIn is CommandProblem for a scope.
func CommandProblemIn(command string, scope Scope) string {
	rc, err := newScopeContext(scope)
	if err != nil {
		return reasonNoContext
	}
	if strings.TrimSpace(command) == "" {
		return reasonNoCommand
	}
	return rc.judgeCommand(command)
}
