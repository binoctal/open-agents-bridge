package delegation

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
)

// After its request a command that follows a round only reads, except for a
// word or two on the way out: that one of its own outputs was closed (the
// round goes on, the command keeps following it), or that it is leaving
// because of a signal. The bridge keeps the latest so that a round cancelled
// for a gone caller says why. A bridge before these words drains them
// unread; a command before them says nothing, and the reason says that.
const (
	WordNote  = "note"
	WordLeave = "leave"

	NoteOutputClosed = "output_closed"
	LeaveSignal      = "signal"
)

// CallerWord is one line a command sends after its request.
type CallerWord struct {
	Type string `json:"type"`
	// Note is NoteOutputClosed; Stream is "stdout" or "stderr".
	Note   string `json:"note,omitempty"`
	Stream string `json:"stream,omitempty"`
	// Cause is LeaveSignal; Signal is its name, e.g. "SIGTERM".
	Cause  string `json:"cause,omitempty"`
	Signal string `json:"signal,omitempty"`
}

// LeaveCause is what a command said before it went away: nothing at all,
// that its output was closed, that a signal ended it.
type LeaveCause struct {
	Signal       string
	OutputClosed []string
}

const keepRunningHint = "；不想因调用方退出而取消，start/send 加 --keep-running（调用方走了这一轮照样跑完，再用 wait --id 跟）"

// Why a round ended for a gone caller, in the words the user reads, when the
// caller left without a word: an exit, a crash, a kill -9, or a command from
// before the words.
const (
	reasonCallerLeft   = "调用方退出了（连接断开，没留原因：进程退出、崩溃或被强制结束），这一轮被取消" + keepRunningHint
	reasonNeverStarted = "调用方退出了（连接断开，没留原因：进程退出、崩溃或被强制结束），这一轮没有启动" + keepRunningHint
)

// reason is the reason of a round cancelled for this cause; started tells a
// round that ran from one still queued.
func (c LeaveCause) reason(started bool) string {
	ending := "这一轮被取消"
	if !started {
		ending = "这一轮没有启动"
	}
	switch {
	case c.Signal == "SIGHUP":
		return "调用方退出了：它的终端或父进程关闭了（收到 SIGHUP），" + ending + keepRunningHint
	case c.Signal != "":
		return "调用方进程收到终止信号（" + c.Signal + "），" + ending + keepRunningHint
	case len(c.OutputClosed) > 0:
		return "调用方的输出管道先被关闭（" + strings.Join(c.OutputClosed, "、") + "），随后调用方退出，" + ending + keepRunningHint
	case started:
		return reasonCallerLeft
	}
	return reasonNeverStarted
}

// callerWords keeps what one connection's command said after its request.
type callerWords struct {
	mu    sync.Mutex
	cause LeaveCause
}

func (w *callerWords) heard(word CallerWord) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case word.Type == WordNote && word.Note == NoteOutputClosed && (word.Stream == "stdout" || word.Stream == "stderr"):
		for _, s := range w.cause.OutputClosed {
			if s == word.Stream {
				return
			}
		}
		w.cause.OutputClosed = append(w.cause.OutputClosed, word.Stream)
	case word.Type == WordLeave && word.Cause == LeaveSignal && validSignalName(word.Signal):
		w.cause.Signal = word.Signal
	}
}

// Cause is what was heard so far; a copy.
func (w *callerWords) Cause() LeaveCause {
	if w == nil {
		return LeaveCause{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return LeaveCause{Signal: w.cause.Signal, OutputClosed: append([]string(nil), w.cause.OutputClosed...)}
}

// validSignalName keeps what goes into a reason to a short upper-case name.
func validSignalName(s string) bool {
	if !strings.HasPrefix(s, "SIG") || len(s) > 12 {
		return false
	}
	for _, r := range s[3:] {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return len(s) > 3
}

// maxWordBytes bounds one line a command sends after its request; a longer
// one is not a word and the rest of the connection is drained unread.
const maxWordBytes = 4096

// listen reads the words of a command until its connection ends.
func (w *callerWords) listen(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 512), maxWordBytes)
	for sc.Scan() {
		var word CallerWord
		if json.Unmarshal(sc.Bytes(), &word) == nil {
			w.heard(word)
		}
	}
	if sc.Err() != nil {
		_, _ = io.Copy(io.Discard, r)
	}
}

type callerWordsKey struct{}

func withCallerWords(ctx context.Context, w *callerWords) context.Context {
	return context.WithValue(ctx, callerWordsKey{}, w)
}

func callerWordsOf(ctx context.Context) *callerWords {
	w, _ := ctx.Value(callerWordsKey{}).(*callerWords)
	return w
}
