package delegation

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// A self-decision (ADR 0011): a session's declaration that this piece of work
// it will do itself — the work is small, it is a discussion, the user asked
// for it directly, or it is the delegation infrastructure itself. Recorded
// with `delegate decide --self`, it opens the gate for that session in that
// repository. The reason text stays on this machine: only its kind is ever
// reported.

// SelfDecisionKinds are the kinds of reason a self-decision gives.
var SelfDecisionKinds = []string{"small", "discussion", "user_asked", "delegation_infra", "other"}

// ValidSelfDecisionKind tells whether kind is one of the kinds.
func ValidSelfDecisionKind(kind string) bool {
	for _, k := range SelfDecisionKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// SelfDecision is one recorded decision of a session to do the work itself.
type SelfDecision struct {
	ID string `json:"id"` // sd-xxxxxx
	// SessionID is the commander session that decided (the engine's
	// SessionID of its environment); the decision holds for it alone.
	SessionID string `json:"sessionId"`
	// Repo is the absolute root of the repository the decision is for.
	Repo string `json:"repo"`
	// Kind is one of SelfDecisionKinds; the only part that leaves the
	// machine, and only when the platform asks (ADR 0016).
	Kind string `json:"kind"`
	// Reason is the one-line explanation. Local only.
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

const selfDecisionsFile = "selfdecisions.json"

var selfIDPattern = regexp.MustCompile(`^sd-[a-z0-9]{6}$`)

// ValidSelfDecisionID tells whether s is a well-formed self-decision id.
func ValidSelfDecisionID(s string) bool { return selfIDPattern.MatchString(s) }

// NewSelfDecisionID mints an id for a self-decision: sd- plus six lower-case
// letters and digits.
func NewSelfDecisionID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 0, 9)
	out = append(out, 's', 'd', '-')
	for i := 0; i < 6; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			n = big.NewInt(time.Now().UnixNano() % int64(len(alphabet)))
			time.Sleep(time.Microsecond)
		}
		out = append(out, alphabet[n.Int64()])
	}
	return string(out)
}

// RecordSelfDecision validates and records a self-decision. The reason is cut
// to one line of at most MaxSelfReasonChars; the rest is refused, not cut.
const MaxSelfReasonChars = 500

// ErrSelfDecisionProblem is the refusal of a self-decision that cannot be
// recorded; its text is for the user as it is.
type ErrSelfDecisionProblem struct{ Reason string }

func (e *ErrSelfDecisionProblem) Error() string { return e.Reason }

// RecordSelfDecision writes a self-decision for this session and repository.
func RecordSelfDecision(configDir, sessionID, repo, kind, reason string) (SelfDecision, error) {
	sd := SelfDecision{ID: NewSelfDecisionID(), SessionID: strings.TrimSpace(sessionID),
		Repo: strings.TrimSpace(repo), Kind: kind, Reason: strings.TrimSpace(reason), At: time.Now()}
	refuse := func(why string) (SelfDecision, error) {
		return SelfDecision{}, &ErrSelfDecisionProblem{Reason: why}
	}
	switch {
	case sd.SessionID == "":
		return refuse("自决记录认的是发起它的 Claude Code 会话，但这里读不到会话编号：请在 Claude Code 会话里（或它的 MCP 工具里）运行")
	case sd.Repo == "":
		return refuse("没有给出仓库路径")
	case !ValidSelfDecisionKind(kind):
		return refuse(fmt.Sprintf("reason-kind 必须是 %s 之一", strings.Join(SelfDecisionKinds, "|")))
	case strings.ContainsAny(sd.Reason, "\r\n"):
		return refuse("reason 必须是一行")
	case len([]rune(sd.Reason)) == 0:
		return refuse("reason 不能为空：一句话说明为什么这件事自己做")
	case len([]rune(sd.Reason)) > MaxSelfReasonChars:
		return refuse(fmt.Sprintf("reason 不能超过 %d 字符", MaxSelfReasonChars))
	}
	if root, problem := repoTopLevel(sd.Repo); problem == "" && root != "" {
		sd.Repo = root
	}
	// The read-modify-write runs under a cross-process lock: the CLI and the
	// MCP tool are their own processes, and two decisions at once must not
	// lose one. The same session and repository again replaces what it said
	// before: one decision holds per pair.
	err := updateLockedFile(selfDecisionsPath(configDir), func(current []byte) ([]byte, error) {
		all := []SelfDecision{}
		if len(current) > 0 {
			if err := json.Unmarshal(current, &all); err != nil {
				return nil, fmt.Errorf("%s 读不了：%w", selfDecisionsFile, err)
			}
		}
		kept := make([]SelfDecision, 0, len(all)+1)
		for _, other := range all {
			if other.SessionID != sd.SessionID || !sameRepoPath(other.Repo, sd.Repo) {
				kept = append(kept, other)
			}
		}
		kept = append(kept, sd)
		data, err := json.MarshalIndent(kept, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	})
	if err != nil {
		return SelfDecision{}, err
	}
	return sd, nil
}

func selfDecisionsPath(configDir string) string {
	return filepath.Join(configDir, selfDecisionsFile)
}

// SelfDecisionsOf reads the self-decisions of this machine, oldest first;
// nil when there are none.
func SelfDecisionsOf(configDir string) ([]SelfDecision, error) {
	data, err := os.ReadFile(selfDecisionsPath(configDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []SelfDecision
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("%s 读不了：%w", selfDecisionsFile, err)
	}
	return all, nil
}
