package delegation

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// The rework gate (docs/delegation-loop-hardening-proposal.md, proposal 1):
// after too many failed checks in a row the bridge stops taking implementer
// rounds until a person unlocks it — on the web, or by telling the commander
// in the conversation to go on (delegate unlock --user-said). One retry fixes
// most slips; a third failure in a row says the plan, not the attempt, is
// wrong, and the commander must not spin on it alone.

// DefaultReworkLimit is how many failed checks in a row are tolerated; the
// next implementer round after one more is refused.
const DefaultReworkLimit = 2

// StatusNeedsHuman is the status of a refused round whose delegation is held
// by the rework gate.
const StatusNeedsHuman = "needs_human"

// UnlockOriginUser marks an unlock a person made from the web.
const UnlockOriginUser = "user"

// UnlockOriginConversation marks an unlock the commander made because the
// person said, in the conversation, to go on; the note holds their words.
const UnlockOriginConversation = "conversation"

// Unlock is one release of the rework gate. Failures before At no longer
// count.
type Unlock struct {
	At     time.Time `json:"at"`
	Note   string    `json:"note,omitempty"`
	Origin string    `json:"origin"`
}

// GateFailure is one failed check counted by the gate.
type GateFailure struct {
	Run     int    `json:"run"`
	Role    string `json:"role"`
	Summary string `json:"summary"`
}

// Gate is the state of the rework gate of a delegation.
type Gate struct {
	FailStreak int  `json:"failStreak"`
	Limit      int  `json:"limit"`
	Blocked    bool `json:"blocked"`
	// Failures are the last failed checks of the streak, newest last.
	Failures []GateFailure `json:"failures"`
	// Environments are the last verify failures that looked like the
	// environment's, not the code's (envfail.go). They count toward neither
	// side of the gate; they are here so `delegate status` can say what was
	// hit and that checking the machine comes first.
	Environments []string `json:"environments,omitempty"`
	// UnlockedAt is when the gate was last released, if ever.
	UnlockedAt *time.Time `json:"unlockedAt,omitempty"`
}

// maxGateFailures bounds the failures a gate carries.
const maxGateFailures = 2

// MaxUnlockNoteChars bounds the note of an unlock.
const MaxUnlockNoteChars = 500

// GateError refuses an implementer round of a held delegation.
type GateError struct{ Gate Gate }

func (e *GateError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "连续 %d 次检查没通过（上限 %d），这个委托已暂停执行者轮，需要人来决定下一步。", e.Gate.FailStreak, e.Gate.Limit)
	for _, f := range e.Gate.Failures {
		fmt.Fprintf(&b, "第 %d 轮（%s）：%s。", f.Run, f.Role, f.Summary)
	}
	b.WriteString("请把情况告诉用户，问要不要继续：用户在对话里说继续，就用 delegate unlock --user-said \"<用户原话>\" 解锁（用户也可以在网页「委托」页解锁）；也可以先发一个调研轮（--explore）弄清原因。")
	return b.String()
}

// gateOf counts the failed checks in a row among the finished rounds,
// leaving out those that ended before the last unlock. An acceptor's PASS
// ends a streak; an acceptor's FAIL and a verify command that failed after a
// completed implementer round add to it. Rounds that did not complete, and
// implementer rounds that asked the commander to decide, count neither way —
// nor does a verify failure that looks like the environment's, not the code's
// (envfail.go): it neither adds nor clears, and lands in Environments.
func gateOf(d Delegation, runs []Run, limit int) Gate {
	g := Gate{Limit: limit, Failures: []GateFailure{}}
	var since time.Time
	if n := len(d.Unlocks); n > 0 {
		at := d.Unlocks[n-1].At
		g.UnlockedAt = &at
		since = at
	}
	var failures []GateFailure
	var environments []string
	for _, run := range runs {
		if !run.Finished || run.EndedAt == nil || !run.EndedAt.After(since) {
			continue
		}
		switch run.Role {
		case RoleAcceptor:
			if run.Status != StatusCompleted || run.Verdict == nil {
				continue
			}
			switch *run.Verdict {
			case VerdictPass:
				failures = nil
			case VerdictFail:
				failures = append(failures, GateFailure{Run: run.Number, Role: run.Role, Summary: acceptorFailSummary(run)})
			}
		case RoleImplementer:
			if run.Explore || run.Readback || run.Status != StatusCompleted || run.Verify == nil || len(run.Escalations) > 0 {
				continue
			}
			if v := run.Verify; v.Problem == "" && v.ExitCode != 0 {
				if v.Environment != "" {
					environments = append(environments, v.Environment)
					continue
				}
				failures = append(failures, GateFailure{Run: run.Number, Role: run.Role, Summary: verifyFailSummary(*v)})
			}
		}
	}
	g.FailStreak = len(failures)
	g.Blocked = g.FailStreak > limit
	if len(failures) > maxGateFailures {
		failures = failures[len(failures)-maxGateFailures:]
	}
	if failures != nil {
		g.Failures = failures
	}
	if len(environments) > maxGateFailures {
		environments = environments[len(environments)-maxGateFailures:]
	}
	if environments != nil {
		g.Environments = environments
	}
	return g
}

func acceptorFailSummary(run Run) string {
	var unmet []string
	for _, c := range run.Criteria {
		if c.Status == CriterionNotMet {
			unmet = append(unmet, c.ID)
		}
	}
	if len(unmet) == 0 {
		return "验收没通过"
	}
	return "验收没通过，未满足：" + Cut(strings.Join(unmet, ", "), 200)
}

func verifyFailSummary(v VerifyResult) string {
	last := ""
	lines := strings.Split(strings.TrimSpace(v.Output), "\n")
	if n := len(lines); n > 0 {
		last = strings.TrimSpace(lines[n-1])
	}
	s := fmt.Sprintf("验证命令 %s 退出码 %d", Cut(oneLine(v.Command), 120), v.ExitCode)
	if last != "" {
		s += "，最后一行：" + Cut(oneLine(last), 200)
	}
	return s
}

// ErrUnlockOrigin: only a person on the web unlocks a delegation.
var ErrUnlockOrigin = errors.New("解锁只能来自用户：在网页上点，或用户在对话里说了继续（delegate unlock --user-said）")

// ErrUnlockUserSaid: an unlock from the conversation carries the person's words.
var ErrUnlockUserSaid = errors.New("对话里解锁要带上用户同意继续的原话（--user-said）；用户没开口，指挥者不能给自己解锁")

// ErrNotBlocked: there is nothing to unlock.
var ErrNotBlocked = errors.New("这个委托没有被返工闸门暂停，不需要解锁")

// Unlock releases the rework gate of a delegation: the failures so far stop
// counting. An unlock comes from a person on the web, or from the
// conversation with the person's words in the note.
func (m *Manager) Unlock(delegationID, note, origin string) (Gate, error) {
	switch {
	case origin != UnlockOriginUser && origin != UnlockOriginConversation:
		return Gate{}, ErrUnlockOrigin
	case origin == UnlockOriginConversation && strings.TrimSpace(note) == "":
		return Gate{}, ErrUnlockUserSaid
	}
	m.submitMu.Lock()
	defer m.submitMu.Unlock()
	d, err := m.opt.Store.Load(delegationID)
	if err != nil {
		return Gate{}, err
	}
	runs, err := m.opt.Store.Runs(delegationID)
	if err != nil {
		return Gate{}, fmt.Errorf("委托记录读不了：%w", err)
	}
	if g := gateOf(d, runs, m.reworkLimit()); !g.Blocked {
		return g, ErrNotBlocked
	}
	now := time.Now()
	d.Unlocks = append(d.Unlocks, Unlock{At: now, Note: Cut(strings.TrimSpace(note), MaxUnlockNoteChars), Origin: origin})
	if err := m.opt.Store.Save(d); err != nil {
		return Gate{}, fmt.Errorf("委托记录写不了：%w", err)
	}
	return gateOf(d, runs, m.reworkLimit()), nil
}

// GateOf reads the rework gate of a delegation.
func (m *Manager) GateOf(delegationID string) (Gate, error) {
	d, err := m.opt.Store.Load(delegationID)
	if err != nil {
		return Gate{}, err
	}
	runs, err := m.opt.Store.Runs(delegationID)
	if err != nil {
		return Gate{}, err
	}
	return gateOf(d, runs, m.reworkLimit()), nil
}

func (m *Manager) reworkLimit() int {
	if m.opt.ReworkLimit > 0 {
		return m.opt.ReworkLimit
	}
	return DefaultReworkLimit
}
