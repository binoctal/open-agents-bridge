package delegation

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// The brief check (ADR 0007): every message the commander sends with start or
// send is read as sections — lines that begin with 【name】 — and numbered
// criteria and questions, and a round whose message lacks what its kind needs
// is refused before anything runs. Plain text only: no model judges a brief.

// The section names a brief is read by. They are the ones the handover
// protocol and the delegate-task skill teach.
const (
	SectionUserWords      = "用户原话"
	SectionQuestions      = "要回答的问题"
	SectionCriteria       = "完成标准"
	SectionChangedFiles   = "改动文件"
	SectionReviewFocus    = "评审重点"
	SectionReadbackOK     = "复述已确认"
	SectionVerifyEvidence = "bridge 附上的最近一次验证"
	SectionLockedTouched  = "本轮触及的定案"
	SectionLockedInject   = "不得推翻的定案"
	SectionLockedCheck    = "定案核对"
)

// ReadbackThreshold is the number of live criteria from which the first
// implementation round must follow a readback, asked for or not.
const ReadbackThreshold = 5

// Bounds past which a brief is called large. Crossing them only adds a
// notice to the round's result; the round is taken as always.
const (
	BriefLargeCriteria = 8
	BriefLargeFiles    = 12
)

// MaxReadbacks is how many readback rounds one delegation may run.
const MaxReadbacks = 3

// reviewWords may not appear in a message to the acceptor: the review stays
// with the commander (ADR 0007, section 4).
var reviewWords = []string{"必改项", "建议项", "评审意见", "评审结论"}

// The kinds of round a brief is checked as.
const (
	BriefExplore     = "explore"
	BriefReadback    = "readback"
	BriefImplementer = "implementer"
	BriefReviewer    = "reviewer"
	BriefAcceptor    = "acceptor"
)

// BriefKindOf is the kind of round a request is.
func BriefKindOf(req Request) string {
	switch {
	case req.Role == RoleImplementer && req.Explore:
		return BriefExplore
	case req.Role == RoleImplementer && req.Readback:
		return BriefReadback
	case req.Role == RoleReviewer:
		return BriefReviewer
	case req.Role == RoleAcceptor:
		return BriefAcceptor
	}
	return BriefImplementer
}

// BriefCriterion is one numbered criterion of a brief.
type BriefCriterion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

func (c BriefCriterion) number() int {
	n, _ := strconv.Atoi(strings.TrimPrefix(c.ID, "C"))
	return n
}

// Void tells whether the criterion was withdrawn.
func (c BriefCriterion) Void() bool { return strings.Contains(c.Text, "作废") }

// HasHowTo tells whether the criterion says how it is checked.
func (c BriefCriterion) HasHowTo() bool { return howTo.MatchString(c.Text) }

// Brief is a message read as sections.
type Brief struct {
	// Raw is the message as it came.
	Raw string
	// Sections maps a section's name to its text (the rest of its heading
	// line and the lines up to the next heading), trimmed.
	Sections map[string]string
	// Criteria are the C lines of 【完成标准】, in order; Duplicates are ids
	// that appear more than once.
	Criteria   []BriefCriterion
	Duplicates []string
	// Questions are the Q ids of 【要回答的问题】.
	Questions []string
}

var (
	// heading: 【name】 at the start of a line, after markdown marks.
	heading = regexp.MustCompile(`^[\s#*>]*【([^】\n]{1,40})】\**(.*)$`)
	// criterionLine: a list mark or none, then C<n>, then a separator.
	criterionLine = regexp.MustCompile(`^\s*(?:[-*+]\s*|\d+[.)、]\s*)?(?:\*\*)?C(\d+)(?:\*\*)?(?:[\s:：.、)）\-—]+|$)(.*)$`)
	questionLine  = regexp.MustCompile(`^\s*(?:[-*+]\s*|\d+[.)、]\s*)?(?:\*\*)?Q(\d+)(?:\*\*)?(?:[\s:：.、)）\-—?？]|$)`)
	howTo         = regexp.MustCompile(`怎么验\s*[:：]?\s*\S`)
)

// ParseBrief reads a message as sections.
func ParseBrief(message string) Brief {
	b := Brief{Raw: message, Sections: map[string]string{}}
	var name string
	var body []string
	flush := func() {
		if name == "" {
			return
		}
		text := strings.TrimSpace(strings.Join(body, "\n"))
		if prev, ok := b.Sections[name]; ok && prev != "" {
			text = prev + "\n" + text
		}
		b.Sections[name] = text
	}
	for _, line := range strings.Split(strings.ReplaceAll(message, "\r\n", "\n"), "\n") {
		if m := heading.FindStringSubmatch(line); m != nil {
			flush()
			name = strings.TrimSpace(m[1])
			body = []string{strings.TrimSpace(m[2])}
			continue
		}
		if name != "" {
			body = append(body, line)
		}
	}
	flush()

	seen := map[string]bool{}
	var current *BriefCriterion
	for _, line := range strings.Split(b.Sections[SectionCriteria], "\n") {
		if m := criterionLine.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[1])
			id := "C" + strconv.Itoa(n)
			if seen[id] {
				b.Duplicates = append(b.Duplicates, id)
			}
			seen[id] = true
			b.Criteria = append(b.Criteria, BriefCriterion{ID: id, Text: strings.TrimSpace(m[2])})
			current = &b.Criteria[len(b.Criteria)-1]
			continue
		}
		if current != nil && strings.TrimSpace(line) != "" {
			current.Text = strings.TrimSpace(current.Text + " " + strings.TrimSpace(line))
		}
	}
	for _, line := range strings.Split(b.Sections[SectionQuestions], "\n") {
		if m := questionLine.FindStringSubmatch(line); m != nil {
			b.Questions = append(b.Questions, "Q"+m[1])
		}
	}
	return b
}

// BriefSizeNotice is the advisory notice for a large implementer brief, ""
// when the brief stays within both bounds. The notice never keeps the round
// from being accepted or run.
func BriefSizeNotice(message string) string {
	b := ParseBrief(message)
	criteria := len(b.Live())
	files := 0
	for _, line := range strings.Split(b.Sections[SectionChangedFiles], "\n") {
		if strings.TrimSpace(line) != "" {
			files++
		}
	}
	if criteria <= BriefLargeCriteria && files <= BriefLargeFiles {
		return ""
	}
	return fmt.Sprintf("任务书偏大（%d 条标准 / %d 个文件），建议下次拆成多个委托", criteria, files)
}

// has tells whether a section is there and not empty.
func (b Brief) has(name string) bool { return strings.TrimSpace(b.Sections[name]) != "" }

// rawWithout is the brief with one section's body cut out: its heading line
// stays, the lines up to the next heading do not. It mirrors the walk of
// ParseBrief, so the two cannot drift on what a heading is.
func (b Brief) rawWithout(name string) string {
	var out []string
	skipping := false
	for _, line := range strings.Split(strings.ReplaceAll(b.Raw, "\r\n", "\n"), "\n") {
		if m := heading.FindStringSubmatch(line); m != nil {
			skipping = strings.TrimSpace(m[1]) == name
			out = append(out, line)
			continue
		}
		if !skipping {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// Live are the criteria that were not withdrawn.
func (b Brief) Live() []BriefCriterion {
	var live []BriefCriterion
	for _, c := range b.Criteria {
		if !c.Void() {
			live = append(live, c)
		}
	}
	return live
}

// BriefError is a message the brief check refused: the round never began.
// It is a mistake of the caller's, answered with exit code 2.
type BriefError struct {
	Kind     string
	Problems []string
	// DelegationID names the delegation, so a refusal over frozen criteria
	// can name the command that prints them.
	DelegationID string
}

func (e *BriefError) Error() string {
	var s strings.Builder
	s.WriteString("这条说明没过 bridge 的格式检查（" + briefKindName(e.Kind) + "），这一轮没有开始：")
	frozen := false
	for i, p := range e.Problems {
		fmt.Fprintf(&s, "\n%d. %s", i+1, p)
		frozen = frozen || strings.HasPrefix(p, frozenMark)
	}
	if frozen {
		id := e.DelegationID
		if id == "" {
			id = "<编号>"
		}
		s.WriteString("\n冻结后的标准不要凭记忆重写：open-agents-bridge delegate criteria --id " + id + " 打印全部冻结原文（作废的也在），整段贴进【完成标准】，只在原文后标「作废」或接着新增编号。")
	}
	s.WriteString("\n段落一律写成单独一行开头的【段落名】，标准写成「C1 …——怎么验：…」；改好后重发同一条命令。")
	return s.String()
}

// frozenMark begins every problem about frozen criteria.
const frozenMark = "【冻结标准】"

func briefKindName(kind string) string {
	switch kind {
	case BriefExplore:
		return "调研轮"
	case BriefReadback:
		return "复述轮"
	case BriefReviewer:
		return "评审轮"
	case BriefAcceptor:
		return "验收轮"
	}
	return "实现轮"
}

// CheckBrief checks a message as the given kind of round, against the
// criteria frozen so far (nil before the first implementation round was
// taken). It answers the problems, none when the message passes.
func CheckBrief(kind string, b Brief, frozen []BriefCriterion) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	needUserWords := func() {
		if !b.has(SectionUserWords) {
			add("缺【%s】：把用户关于这件事说过的话原样贴上，委托会话看不到你们的对话", SectionUserWords)
		}
	}
	needCriteria := func(withHowTo bool) {
		if len(b.Live()) == 0 {
			add("缺【%s】或里面没有一条有效的 C 编号：每条一行，写成「C1 …——怎么验：…」", SectionCriteria)
			return
		}
		if !withHowTo {
			return
		}
		var missing []string
		for _, c := range b.Live() {
			if !c.HasHowTo() {
				missing = append(missing, c.ID)
			}
		}
		if len(missing) > 0 {
			add("%s 没写「怎么验」：每条没作废的标准后面写一句怎么核对，如「——怎么验：npm test -- todo-sort」", strings.Join(missing, "、"))
		}
	}

	switch kind {
	case BriefExplore:
		needUserWords()
		if len(b.Questions) == 0 {
			add("缺【%s】或里面没有 Q 编号：调研轮要写清要回答哪些问题，每条一行，写成「Q1 …」", SectionQuestions)
		}
	case BriefReadback, BriefImplementer:
		needUserWords()
		needCriteria(true)
	case BriefReviewer:
		needCriteria(false)
		if !b.has(SectionChangedFiles) {
			add("缺【%s】：把执行者结果里的改动文件逐行列上，评审者据此看改动", SectionChangedFiles)
		}
	case BriefAcceptor:
		needUserWords()
		needCriteria(true)
		// The criteria are the frozen text pasted verbatim; a word of the
		// reviewer's vocabulary inside their own wording (dl-35r3ot's C2
		// carried one in its title) must not fail an acceptance. Everything
		// outside that section is the commander's own words and stays checked.
		scan := b.rawWithout(SectionCriteria)
		var found []string
		for _, w := range reviewWords {
			if strings.Contains(scan, w) {
				found = append(found, w)
			}
		}
		if len(found) > 0 {
			add("验收说明里出现了评审的字样（%s）：评审意见只给指挥者，不给验收者，删掉这些内容", strings.Join(found, "、"))
		}
	}
	if len(b.Duplicates) > 0 {
		add("标准编号重复：%s；每个编号只能出现一次", strings.Join(b.Duplicates, "、"))
	}
	if frozen != nil && len(b.Criteria) > 0 {
		problems = append(problems, frozenProblems(frozen, b.Criteria)...)
	}
	return problems
}

// frozenProblems holds a list of criteria to the frozen one: every frozen id
// is there, its text unchanged unless withdrawn after the original text, and
// new ids follow on from the highest without a gap.
func frozenProblems(frozen, now []BriefCriterion) []string {
	var problems []string
	byID := map[string]BriefCriterion{}
	for _, c := range now {
		byID[c.ID] = c
	}
	var missing, changed []string
	top := 0
	for _, f := range frozen {
		if n := f.number(); n > top {
			top = n
		}
		c, ok := byID[f.ID]
		if !ok {
			missing = append(missing, f.ID)
			continue
		}
		if !sameOrWithdrawn(f.Text, c.Text) {
			changed = append(changed, f.ID)
		}
	}
	if len(missing) > 0 {
		var p strings.Builder
		fmt.Fprintf(&p, "%s标准在第一轮实现后已冻结，这条说明少了 %s：每次都要列出全部已有编号，不要的在原文后标「作废」并写原因。冻结时的原文：", frozenMark, strings.Join(missing, "、"))
		for _, id := range missing {
			i, _ := frozenIndex(frozen, id)
			p.WriteString("\n   " + id + " " + frozen[i].Text)
		}
		problems = append(problems, p.String())
	}
	for _, id := range changed {
		i, _ := frozenIndex(frozen, id)
		problems = append(problems, fmt.Sprintf("%s%s 的原文和冻结时不一样：冻结后原文不能改，要变只能在原文后标「作废」并写原因，再新增一条\n   冻结时原文：%s %s\n   差别：%s",
			frozenMark, id, id, frozen[i].Text, criterionDiff(frozen[i].Text, byID[id].Text)))
	}
	var added []int
	for _, c := range now {
		if _, ok := frozenIndex(frozen, c.ID); !ok {
			added = append(added, c.number())
		}
	}
	for i, n := range added {
		if n != top+1+i {
			problems = append(problems, fmt.Sprintf("新增的标准要从 C%d 起按顺序编号，不跳号（这条说明写的是 C%d）", top+1, n))
			break
		}
	}
	return problems
}

func frozenIndex(frozen []BriefCriterion, id string) (int, bool) {
	for i, f := range frozen {
		if f.ID == id {
			return i, true
		}
	}
	return 0, false
}

// sameOrWithdrawn tells whether now is the frozen text, or the frozen text
// with a withdrawal after it.
func sameOrWithdrawn(frozen, now string) bool {
	f, n := normalizeCriterion(frozen), normalizeCriterion(now)
	if f == n {
		return true
	}
	return strings.HasPrefix(n, f) && strings.Contains(n[len(f):], "作废")
}

// criterionDiff says in a line where now departs from the frozen text: the
// stretch each has that the other has not, with a little context around it.
func criterionDiff(frozen, now string) string {
	f, n := []rune(normalizeCriterion(frozen)), []rune(normalizeCriterion(now))
	pre := 0
	for pre < len(f) && pre < len(n) && f[pre] == n[pre] {
		pre++
	}
	suf := 0
	for suf < len(f)-pre && suf < len(n)-pre && f[len(f)-1-suf] == n[len(n)-1-suf] {
		suf++
	}
	gone, added := string(f[pre:len(f)-suf]), string(n[pre:len(n)-suf])
	where := "（在开头）"
	if pre > 0 {
		where = "（在「" + tailRunes(string(f[:pre]), diffContext) + "」之后）"
	}
	switch {
	case gone == "" && suf == 0:
		return "原文后面多了「" + clipRunes(added, diffClip) + "」，但没写「作废」：冻结后追加的只能是作废说明，补充要求请新增一条"
	case gone == "":
		return "这次多出「" + clipRunes(added, diffClip) + "」" + where
	case added == "" && suf == 0:
		return "这次少了原文结尾的「" + clipRunes(gone, diffClip) + "」"
	case added == "":
		return "这次少了「" + clipRunes(gone, diffClip) + "」" + where
	}
	return "冻结时是「" + clipRunes(gone, diffClip) + "」，这次写成「" + clipRunes(added, diffClip) + "」" + where
}

const (
	diffClip    = 80
	diffContext = 20
)

func clipRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

func tailRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-n:])
}

func normalizeCriterion(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "**", "")), " ")
}

// MergeFrozen is the frozen list after a message that passed the check: the
// texts it carries (withdrawals included) and the ids it added.
// The check made sure now holds every frozen id, so it is the new list.
func MergeFrozen(frozen, now []BriefCriterion) []BriefCriterion {
	if len(now) == 0 {
		return frozen
	}
	return append([]BriefCriterion(nil), now...)
}

// VerifyEvidence is the section the bridge puts after a message to the
// acceptor: the latest verify run of the implementer, as it ran.
func VerifyEvidence(v *VerifyResult) string {
	if v == nil {
		return ""
	}
	var s strings.Builder
	s.WriteString("\n\n【" + SectionVerifyEvidence + "】\n")
	s.WriteString("命令：" + v.Command + "\n")
	switch {
	case VerifyOutcomeOf(*v) == VerifyRefused:
		s.WriteString("结果：没有运行（被命令规则拦下）。这不是测试结果，不能当作通过，也不能当作测试失败：" + v.Problem + "\n")
	case v.Problem != "":
		s.WriteString("没有跑完：" + v.Problem + "\n")
	default:
		fmt.Fprintf(&s, "退出码：%d\n", v.ExitCode)
	}
	if out := strings.TrimSpace(v.Output); out != "" {
		s.WriteString("输出末尾：\n```\n" + out + "\n```\n")
	}
	return s.String()
}
