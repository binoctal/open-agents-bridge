package delegation

import (
	"fmt"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// Loop detection (proposal 6). The stall check only sees an engine that has
// gone quiet; a model that reads the same file over and over, or runs the
// same failing command again and again, keeps the line busy and is never
// stalled. The tracker fingerprints each ended tool call and counts repeats.
// Phase one only observes: a signal is a line in the stream, a field of the
// result and of the record, and a number on the stats channel. Phase two —
// ending the round at twice a threshold — stays off unless Options.LoopCancel
// turns it on. An explore round is the one exception: reading the same file
// at the read threshold ends it, because reading on in a circle is its whole
// failure mode; repeated commands stay observations there.

// Kinds of loop signal.
const (
	LoopRepeatRead    = "repeatRead"
	LoopRepeatCommand = "repeatCommand"
	LoopNoEdit        = "noEdit"
)

// Thresholds of the first phase; phase two ends the round at twice these.
const (
	loopReadThreshold    = 4
	loopCommandThreshold = 5
	loopNoEditThreshold  = 60
	loopCancelFactor     = 2
	// maxLoopSignals caps the list a round keeps; the count stays true.
	maxLoopSignals = 20
)

// LoopSignal is one pattern that looked like going in circles. Count is the
// highest number seen for it in the round.
type LoopSignal struct {
	Kind   string `json:"kind"`
	Target string `json:"target,omitempty"`
	Count  int    `json:"count"`
}

// loopTracker counts the calls of one round. It is used by the round's own
// goroutine only.
type loopTracker struct {
	// explore is true only for a Request.Explore round: its repeat-read
	// signal may end the round at the first threshold. readOnly is true for
	// explore and readback rounds, whose long run without an edit is their job.
	explore   bool
	readOnly  bool
	workspace string
	// calls keeps what the updates of an open call said so far; a call is
	// counted once, when it ends.
	calls map[string]*loopCall
	// reads counts the reads of each path since the last edit; commands
	// counts each command over the whole round.
	reads    map[string]int
	commands map[string]int
	noEdit   int
	signals  []LoopSignal
	// index finds the signal of a kind and target.
	index map[string]int
}

type loopCall struct {
	kind, command, path string
}

func newLoopTracker(explore, readOnly bool, workspace string) *loopTracker {
	return &loopTracker{
		explore:   explore,
		readOnly:  readOnly,
		workspace: workspace,
		calls:     map[string]*loopCall{},
		reads:     map[string]int{},
		commands:  map[string]int{},
		index:     map[string]int{},
	}
}

// observe takes one tool call message. It returns a signal the first time a
// pattern crosses its threshold (to be written as a line), and a reason when
// the pattern reached the count at which its round may be ended.
func (t *loopTracker) observe(tc protocol.ToolCall) (fresh *LoopSignal, over string) {
	call := t.calls[tc.ID]
	if call == nil {
		call = &loopCall{}
		t.calls[tc.ID] = call
	}
	if tc.Kind != "" {
		call.kind = tc.Kind
	}
	if cmd := toolCommand(tc.Input); cmd != "" {
		call.command = normalizeCommand(cmd)
	}
	if p := toolPath(tc.Input, t.workspace); p != "" {
		call.path = p
	}
	if !toolEnded(tc.Status) {
		return nil, ""
	}
	delete(t.calls, tc.ID)

	switch call.kind {
	case "edit":
		// An edit is progress: reads start over, and so does the run of
		// calls without one.
		t.reads = map[string]int{}
		t.noEdit = 0
		return nil, ""
	case "read":
		if call.path != "" {
			t.reads[call.path]++
			fresh, over = t.note(LoopRepeatRead, call.path, t.reads[call.path], loopReadThreshold)
		}
	case "execute":
		if call.command != "" {
			t.commands[call.command]++
			fresh, over = t.note(LoopRepeatCommand, call.command, t.commands[call.command], loopCommandThreshold)
		}
	}
	if t.readOnly {
		// An explore or readback round only reads; a long run without an
		// edit is its job.
		return fresh, over
	}
	t.noEdit++
	f, o := t.note(LoopNoEdit, "", t.noEdit, loopNoEditThreshold)
	if fresh == nil {
		fresh = f
	}
	if over == "" {
		over = o
	}
	return fresh, over
}

// note records a count against its threshold.
func (t *loopTracker) note(kind, target string, count, threshold int) (*LoopSignal, string) {
	if count < threshold {
		return nil, ""
	}
	key := kind + "\x00" + target
	var fresh *LoopSignal
	if i, ok := t.index[key]; ok {
		if count > t.signals[i].Count {
			t.signals[i].Count = count
		}
	} else if len(t.signals) < maxLoopSignals {
		t.index[key] = len(t.signals)
		t.signals = append(t.signals, LoopSignal{Kind: kind, Target: Cut(target, MaxEventTextChars), Count: count})
		s := t.signals[len(t.signals)-1]
		fresh = &s
	}
	cancelAt := threshold * loopCancelFactor
	if t.explore {
		if kind != LoopRepeatRead {
			return fresh, ""
		}
		cancelAt = threshold
	}
	if count >= cancelAt {
		return fresh, loopReason(LoopSignal{Kind: kind, Target: target, Count: count})
	}
	return fresh, ""
}

// list is what the result and the record carry: nil when nothing fired.
func (t *loopTracker) list() []LoopSignal {
	if len(t.signals) == 0 {
		return nil
	}
	out := make([]LoopSignal, len(t.signals))
	copy(out, t.signals)
	return out
}

// normalizeCommand makes runs of the same command look the same: the
// whitespace between words does not matter.
func normalizeCommand(cmd string) string {
	return strings.Join(strings.Fields(cmd), " ")
}

// loopReason is the line (and the reason of phase two) a signal gets.
func loopReason(s LoopSignal) string {
	switch s.Kind {
	case LoopRepeatRead:
		return fmt.Sprintf("疑似绕圈：上次改动以来读了 %s %d 次", s.Target, s.Count)
	case LoopRepeatCommand:
		return fmt.Sprintf("疑似绕圈：同一命令跑了 %d 次：%s", s.Count, s.Target)
	default:
		return fmt.Sprintf("疑似绕圈：连续 %d 次工具调用没有改动", s.Count)
	}
}
