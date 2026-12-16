package skill

import (
	"regexp"
	"strings"
	"testing"
)

// headings are the skill's nine sections: eight ways of working that must
// read the same whatever tool the main session runs in, then the tool part.
var headings = []string{
	"## 开工前",
	"## 固定节奏",
	"## 分工",
	"## 原话与完成标准",
	"## 大任务先复述",
	"## 每轮汇报",
	"## 可以自己动手的条件",
	"## 验收通过之后",
	"## 在这个工具里怎么跑命令",
}

// toolOnly are instructions that belong to one tool. The ways of working
// must not depend on them.
var toolOnly = []string{
	"Bash", "heredoc", "/tasks", "Ctrl+T", "run_in_background", "TodoWrite",
	"Claude Code", "claude", "后台",
}

// forbidden has no place anywhere in the skill: variables and paths that
// carry an identity, and the opening words of a delegated role's prompt.
var forbidden = []string{"ANTHROPIC_", "CLAUDE_CODE_", "claude-config", "{{message}}", "你是这一轮的"}

// credentialLooking matches an assignment to an upper-case name, a key, or a
// bearer header: nothing in the skill should look like any of them. The
// bearer pattern wants a literal token shape — an env-var placeholder such as
// "$SESSION_TOKEN" is documentation the cloud-session section must show, not a
// credential; a leaked value never starts with a dollar.
var credentialLooking = []*regexp.Regexp{
	regexp.MustCompile(`[A-Z][A-Z0-9_]{2,}\s*=\s*\S+`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9_-]{8,}`),
}

// subcommands are the nine delegation sub-commands the tool part explains.
var subcommands = []string{"init", "regroup", "lock-release", "start", "send", "status", "log", "cancel", "open"}

// skillText returns the two layers of the skill: the ways of working and the
// part about this tool.
func skillText(t *testing.T) (working, toolPart string) {
	t.Helper()
	content, err := FS.ReadFile(DirName + "/SKILL.md")
	if err != nil {
		t.Fatalf("embedded skill: %v", err)
	}
	working, toolPart, ok := strings.Cut(string(content), "\n"+headings[len(headings)-1]+"\n")
	if !ok {
		t.Fatalf("the skill has no section %q", headings[len(headings)-1])
	}
	return working, "\n" + toolPart
}

func TestSkillKeepsEverySectionInOrder(t *testing.T) {
	content, err := FS.ReadFile(DirName + "/SKILL.md")
	if err != nil {
		t.Fatalf("embedded skill: %v", err)
	}
	text := string(content)
	from := 0
	for _, h := range headings {
		i := strings.Index(text[from:], "\n"+h+"\n")
		if i < 0 {
			t.Errorf("section %q is missing (or not a level-2 heading of its own)", h)
			continue
		}
		from += i + 1
	}
}

// Spec: the ways of working are written once and say nothing about a
// particular tool; only the last section may.
func TestWaysOfWorkingDoNotDependOnOneTool(t *testing.T) {
	working, _ := skillText(t)
	for _, word := range toolOnly {
		if strings.Contains(working, word) {
			t.Errorf("the tool-neutral part of the skill mentions %q; it belongs in the last section", word)
		}
	}
}

func TestSkillCarriesNoIdentityAndNoRolePrompt(t *testing.T) {
	working, toolPart := skillText(t)
	for _, word := range forbidden {
		if strings.Contains(working, word) || strings.Contains(toolPart, word) {
			t.Errorf("the skill contains %q", word)
		}
	}
	for _, pattern := range credentialLooking {
		for name, text := range map[string]string{"ways of working": working, "tool part": toolPart} {
			if found := pattern.FindString(text); found != "" {
				t.Errorf("the %s of the skill contains a credential-looking %q", name, found)
			}
		}
	}
}

// The tool part is what v1 promises: the four Claude Code habits, the seven
// sub-commands, and the rule that the main session never starts the bridge.
func TestToolPartExplainsClaudeCodeAndEverySubcommand(t *testing.T) {
	_, toolPart := skillText(t)
	for _, word := range []string{"Claude Code", "Bash", "heredoc", "/tasks", "Ctrl+T"} {
		if !strings.Contains(toolPart, word) {
			t.Errorf("the tool part of the skill does not explain %q", word)
		}
	}
	for _, name := range subcommands {
		if !regexp.MustCompile("(^|[^A-Za-z])" + name + "([^A-Za-z]|$)").MatchString(toolPart) {
			t.Errorf("the tool part of the skill does not mention the %s sub-command", name)
		}
	}
	if !strings.Contains(toolPart, "不会代你启动 bridge") {
		t.Error("the skill must tell the main session that no delegation command starts the bridge for it")
	}
}

// A background command of Claude Code that names no timeout is killed at ten
// minutes, and a round whose caller goes away is cancelled with it: in the
// first real-model experiment the first round was lost that way in four of
// seven delegations. The tool part must tell the main session to set one.
func TestToolPartTellsTheMainSessionToSetTheTimeout(t *testing.T) {
	_, toolPart := skillText(t)
	if !strings.Contains(toolPart, "`run_in_background: true` 和 `timeout: ") {
		t.Error("the tool part does not tell the main session to set a timeout next to run_in_background")
	}
}

// The model of a delegated session is shown only the engine's generic refusal
// for a command the local policy refused, so the main session is the one who
// reads the reason. A command that is simply not on the allow-list (cp, mkdir,
// …) is the case it would otherwise take for a fault: the ways of working
// must name that reason.
func TestWaysOfWorkingNameTheCommandList(t *testing.T) {
	working, _ := skillText(t)
	if !strings.Contains(working, "命令不在允许清单里") {
		t.Error("the ways of working do not tell the main session that a command outside the allow-list is refused, or how that refusal is worded")
	}
}

// The acceptor verifies by running things and can run only what the
// allow-list has. A verification step it cannot run is reported as not run,
// and a criterion left unverified counts as not met, so the ways of working
// must tell the main session to write steps the acceptor can run (every
// real-model round so far spent at least one turn on a probe of the
// acceptor's own that was refused).
func TestWaysOfWorkingKeepVerificationRunnable(t *testing.T) {
	working, _ := skillText(t)
	if !strings.Contains(working, "验收者能跑的命令") {
		t.Error("the ways of working do not tell the main session that the verification steps must be commands the acceptor can run")
	}
}

// Users cannot read a dl- id, so reports name the delegation by its title
// and keep the id for kickoff and wrap-up only.
func TestWaysOfWorkingNameTheDelegationByItsTitle(t *testing.T) {
	working, tool := skillText(t)
	for _, want := range []string{"委托「标题」", "中间各轮只写标题"} {
		if !strings.Contains(working, want) {
			t.Errorf("the ways of working lack %q", want)
		}
	}
	if !strings.Contains(tool, "--title") || !strings.Contains(tool, "title?") {
		t.Error("the tool part does not pass a title at init")
	}
}

// The frontmatter is what a skill loader reads first: a name that matches
// the directory, a description as one plain YAML scalar.
func TestSkillFrontmatterIsWellFormed(t *testing.T) {
	content, err := FS.ReadFile(DirName + "/SKILL.md")
	if err != nil {
		t.Fatalf("embedded skill: %v", err)
	}
	text := string(content)
	end, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		t.Fatal("the skill does not start with a frontmatter block")
	}
	front, _, ok := strings.Cut(end, "\n---\n")
	if !ok {
		t.Fatal("the skill's frontmatter block is not closed")
	}
	fields := map[string]string{}
	for _, line := range strings.Split(front, "\n") {
		key, value, ok := strings.Cut(line, ": ")
		if !ok {
			t.Errorf("frontmatter line %q is not `key: value`", line)
			continue
		}
		fields[key] = value
		if strings.Contains(value, ": ") || strings.Contains(value, " #") {
			t.Errorf("the %s must be one plain YAML scalar; it contains \": \" or \" #\": %q", key, value)
		}
	}
	if got := fields["name"]; got != DirName {
		t.Errorf("frontmatter name = %q, want the directory name %q", got, DirName)
	}
	if description := fields["description"]; description == "" || len([]rune(description)) > 1024 {
		t.Errorf("frontmatter description has %d characters, want 1 to 1024", len([]rune(description)))
	}
}

func TestFilesListsTheSkillRelativeToItsDirectory(t *testing.T) {
	files, err := Files()
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	for rel, content := range files {
		if strings.HasPrefix(rel, DirName) || strings.Contains(rel, "\\") || strings.HasPrefix(rel, "/") {
			t.Errorf("file path %q is not relative to the skill directory", rel)
		}
		embedded, err := FS.ReadFile(DirName + "/" + rel)
		if err != nil {
			t.Errorf("file %q is not in the embedded directory: %v", rel, err)
			continue
		}
		if content != string(embedded) {
			t.Errorf("file %q differs from the embedded file", rel)
		}
	}
	if _, ok := files["SKILL.md"]; !ok {
		t.Errorf("Files = %v, want SKILL.md among them", files)
	}
}

// ADR 0007: the bridge refuses a brief without its sections, and a large task
// is read back before the first implementation round.
func TestWaysOfWorkingExplainTheBriefCheckAndTheReadback(t *testing.T) {
	working, tool := skillText(t)
	for _, want := range []string{"怎么验", "【改动文件】", "【复述已确认】", "最多 3 轮复述", "bridge 附上的最近一次验证"} {
		if !strings.Contains(working, want) {
			t.Errorf("the ways of working lack %q", want)
		}
	}
	for _, want := range []string{"--readback", "readback: true", "没过格式检查"} {
		if !strings.Contains(tool, want) {
			t.Errorf("the tool part lacks %q", want)
		}
	}
}

// ADR 0018: the skill teaches writing a decision down with decision add the
// moment the user decides, and the 【定案核对】 section of an implementer
// brief whose paths a locked decision governs.
func TestSkillTeachesDecisionAddAndTheLockedCheckSection(t *testing.T) {
	working, _ := skillText(t)
	if !strings.Contains(working, "decision add") || !strings.Contains(working, "当下") {
		t.Error("the skill must tell the commander to run decision add the moment the user decides, not afterwards")
	}
	if !strings.Contains(working, "【定案核对】") || !strings.Contains(working, "沿用") || !strings.Contains(working, "变更") {
		t.Error("the skill must explain the 【定案核对】 section with its 沿用/变更 lines")
	}
	if !strings.Contains(working, "只能写一行") {
		t.Error("the skill must say 沿用 and 变更 for one id are mutually exclusive")
	}
	if !strings.Contains(working, "别删委托分支") || !strings.Contains(working, "squash 或 rebase") {
		t.Error("the skill must state the manual-merge branch and squash/rebase limits")
	}
}
