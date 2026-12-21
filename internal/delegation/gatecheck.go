package delegation

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The delegation gate (ADR 0011): a Claude Code session about to edit the
// code of a repository that can delegate must first have said how the work is
// to be done — delegated it, or recorded a self-decision. The gate-check hook
// (`delegate gate-check`, written into the user settings by `delegate setup`)
// asks this before Edit/Write/MultiEdit/NotebookEdit calls; it denies with
// the two ways out, and it never stands in the way of the work itself:
// markdown, the Claude configuration, a delegation workspace, or a check that
// itself fails all pass.

// GateCheckInput is what a PreToolUse hook of Claude Code sends on its stdin.
type GateCheckInput struct {
	SessionID string         `json:"session_id"`
	Cwd       string         `json:"cwd"`
	ToolName  string         `json:"tool_name"`
	ToolInput map[string]any `json:"tool_input"`
}

// FilePath is the file the tool call is about: file_path for the edit tools,
// notebook_path for NotebookEdit; "" when the call names none.
func (in GateCheckInput) FilePath() string {
	for _, name := range []string{"file_path", "notebook_path"} {
		if s, ok := in.ToolInput[name].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// GateCheckOptions is what a check runs against.
type GateCheckOptions struct {
	ConfigDir string
	// ClaudeConfigDir is where the Claude Code configuration lives
	// (CLAUDE_CONFIG_DIR or ~/.claude); a file below it is never gated.
	ClaudeConfigDir string
	// Now is the clock, for the (date, project) counting. Nil means time.Now.
	Now func() time.Time
}

// GateCheckVerdict is the outcome of one check. A check that itself fails
// allows the edit and carries the trouble in Problem, for the local log.
type GateCheckVerdict struct {
	Allow bool
	// Deny is the message for the model when the edit is refused.
	Deny string
	// Counted says the edit was undeclared and the gate off, so it was
	// counted under (date, project) instead of refused.
	Counted bool
	// Problem is the internal trouble, if any.
	Problem string
}

// GateCheck judges one tool call. Everything it cannot hold to the rules —
// a file it cannot place, a repository without the entry skill, a store it
// cannot read — passes, with the trouble in Problem.
func GateCheck(in GateCheckInput, opt GateCheckOptions) GateCheckVerdict {
	v := GateCheckVerdict{Allow: true}
	trouble := func(format string, args ...any) GateCheckVerdict {
		v.Problem = fmt.Sprintf(format, args...)
		return v
	}

	file := in.FilePath()
	if file == "" {
		return v // nothing edited that the gate could speak to
	}
	if !filepath.IsAbs(file) {
		base := in.Cwd
		if base == "" {
			base, _ = os.Getwd()
		}
		file = filepath.Join(base, file)
	}
	// Markdown is a document, not the code the gate guards.
	if strings.EqualFold(filepath.Ext(file), ".md") {
		return v
	}
	// The Claude Code configuration itself: skills, settings, memory.
	if withinDir(opt.ClaudeConfigDir, file) {
		return v
	}
	root, problem := repoTopLevel(filepath.Dir(file))
	if problem != "" {
		return trouble("查不到「%s」所在的仓库：%s", file, problem)
	}
	if root == "" {
		return v // not a repository: nothing here can be delegated
	}
	if !gateSkillReachable(root, opt.ClaudeConfigDir) {
		return v // the repository cannot delegate: the gate has nothing to say
	}

	// The store of this machine's delegations and self-decisions.
	store := NewStore(opt.ConfigDir)
	list, err := store.List()
	if err != nil {
		return trouble("委托记录读不了：%v", err)
	}
	for _, d := range list {
		if withinDir(d.Workspace, file) || (d.Root != "" && withinDir(d.Root, file)) {
			return v // the file is inside a delegation workspace: delegated work
		}
	}
	if in.SessionID != "" {
		for _, d := range list {
			if d.gateCovers(root) && slices.Contains(d.CommanderSessions, in.SessionID) {
				return v // this session made a delegation of this repository
			}
		}
		decided, err := SelfDecisionsOf(opt.ConfigDir)
		if err != nil {
			return trouble("自决记录读不了：%v", err)
		}
		for _, sd := range decided {
			if sd.SessionID == in.SessionID && sameRepoPath(sd.Repo, root) {
				return v // this session declared doing the work itself
			}
		}
	}

	if !GateEnabled(opt.ConfigDir) {
		// The gate is off on the cloud: an undeclared edit is counted under
		// (date, project) for the report, not refused.
		if err := CountUndeclaredEdit(opt.ConfigDir, repoProjectName(root), gateNow(opt.Now)); err != nil {
			return trouble("未表态改动计数写不下来：%v", err)
		}
		v.Counted = true
		return v
	}
	v.Allow = false
	v.Deny = fmt.Sprintf("这一步要改「%s」的代码，先说清这件事怎么做：\n"+
		"1) 委托出去：open-agents-bridge delegate init --repo %s 建一个委托，把任务交给执行者去做；\n"+
		"2) 这件事适合自己做：open-agents-bridge delegate decide --self --reason-kind <small|discussion|user_asked|delegation_infra|other> --reason \"<一句话说明>\"（MCP 工具 delegate_decide 一样）。\n"+
		"登记之后再继续改。", repoProjectName(root), root)
	return v
}

// gateCovers tells whether the delegation is of this repository: its main
// repository, or one of the siblings and submodules of its project.
func (d Delegation) gateCovers(root string) bool {
	if sameRepoPath(d.SourceRepo, root) {
		return true
	}
	for _, r := range d.Repos {
		if sameRepoPath(r.SourceRepo, root) {
			return true
		}
	}
	return false
}

// gateSkillReachable tells whether the delegate-entry skill is installed for
// this repository: in the repository itself, or in the person's own Claude
// Code skills.
func gateSkillReachable(repoRoot, claudeDir string) bool {
	for _, dir := range []string{
		filepath.Join(repoRoot, ".claude"),
		claudeDir,
	} {
		if dir == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, "skills", "delegate-entry")); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

// repoTopLevel is the root of the git repository holding dir: "" with no
// problem when dir is inside none — a directory that does not exist yet
// counts as its nearest existing ancestor, which is where git would look —
// and a problem when git itself failed (the caller passes and logs that).
func repoTopLevel(dir string) (root, problem string) {
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if strings.Contains(stderr.String(), "not a git repository") {
			return "", "" // no repository here: nothing the gate guards
		}
		return "", fmt.Sprintf("git rev-parse 失败：%v：%s", err, strings.TrimSpace(stderr.String()))
	}
	root = strings.TrimSpace(string(out))
	if root == "" {
		return "", ""
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return root, ""
}

// withinDir tells whether path is dir itself or below it, without following
// symbolic links (the gate speaks of the paths as they are written).
func withinDir(dir, path string) bool {
	if dir == "" {
		return false
	}
	dir = filepath.Clean(dir)
	path = filepath.Clean(path)
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// sameRepoPath compares two spellings of a repository root: equal once the
// symbolic links of both are resolved — a repository reached through a link is
// still that repository — or, when a path cannot be resolved (it may already
// be gone), once both are merely cleaned.
func sameRepoPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return realPath(a) == realPath(b)
}

func realPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return filepath.Clean(p)
}

// repoProjectName is what a repository is called in the gate's counts: the
// name of its top directory.
func repoProjectName(root string) string {
	name := filepath.Base(filepath.Clean(root))
	if name == "/" || name == "." {
		return "repo"
	}
	return name
}

func gateNow(now func() time.Time) time.Time {
	if now != nil {
		return now()
	}
	return time.Now()
}

// The effective setting of the gate — the cloud card after the local file's
// field-level takeover — cached on this machine: the hook must never wait on
// a network. The bridge refreshes the cache whenever it resolves the
// delegation config; a missing or unreadable cache means the setting's own
// default, true.

const gateConfigFile = "delegation-gate.json"

// WriteGateEnabled caches whether the gate is on.
func WriteGateEnabled(configDir string, enabled bool) error {
	data, err := json.Marshal(struct {
		GateEnabled bool      `json:"gateEnabled"`
		At          time.Time `json:"at"`
	}{GateEnabled: enabled, At: time.Now()})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(configDir, gateConfigFile), append(data, '\n'), 0o644)
}

// GateEnabled tells whether the gate is on: the cached effective setting,
// true when nothing is cached (the setting's own default).
func GateEnabled(configDir string) bool {
	data, err := os.ReadFile(filepath.Join(configDir, gateConfigFile))
	if err != nil {
		return true
	}
	var cached struct {
		GateEnabled *bool `json:"gateEnabled"`
	}
	if json.Unmarshal(data, &cached) != nil || cached.GateEnabled == nil {
		return true
	}
	return *cached.GateEnabled
}

// GateEventRow is one (date, project) count of undeclared edits that happened
// while the gate was off: the evidence for the report that says how much the
// gate would have stood in the way.
type GateEventRow struct {
	Date            string `json:"date"`
	Project         string `json:"project"`
	UndeclaredEdits int    `json:"undeclaredEdits"`
}

const gateEventsFile = "delegation-gate-events.json"

// CountUndeclaredEdit adds one undeclared edit of project to the count of the
// day of at. The read-modify-write runs under a cross-process lock: a hook is
// its own process, and two of them counting at once must not lose one.
func CountUndeclaredEdit(configDir, project string, at time.Time) error {
	date := at.Format("2006-01-02")
	return updateLockedFile(filepath.Join(configDir, gateEventsFile), func(current []byte) ([]byte, error) {
		rows := []GateEventRow{}
		if len(current) > 0 {
			if err := json.Unmarshal(current, &rows); err != nil {
				return nil, fmt.Errorf("%s 读不了：%w", gateEventsFile, err)
			}
		}
		for i := range rows {
			if rows[i].Date == date && rows[i].Project == project {
				rows[i].UndeclaredEdits++
				return marshalGateEventRows(rows)
			}
		}
		rows = append(rows, GateEventRow{Date: date, Project: project, UndeclaredEdits: 1})
		return marshalGateEventRows(rows)
	})
}

func marshalGateEventRows(rows []GateEventRow) ([]byte, error) {
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// GateEventRows reads every counted (date, project); nil when none are.
func GateEventRows(configDir string) ([]GateEventRow, error) {
	data, err := os.ReadFile(filepath.Join(configDir, gateEventsFile))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []GateEventRow
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("%s 读不了：%w", gateEventsFile, err)
	}
	return rows, nil
}

// LogGateCheck appends one line to the gate's local log — the trouble of a
// check that passed anyway, or a refusal, both with their time. The log stays
// on this machine.
func LogGateCheck(configDir, line string) {
	path := filepath.Join(configDir, "delegations", "gate-check.log")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), strings.ReplaceAll(line, "\n", " "))
}
