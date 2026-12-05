package delegation

import (
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
)

// follower is a start or send command following its round. Two things can
// happen to it before the result: one of its outputs is closed (a pipe whose
// reader went away, e.g. `| head`), or a signal ends it.
//
// A closed output does not end the command: the round runs on, its result is
// recorded, the command keeps reading to the end and ends with the round's
// own code. It tells the bridge (so that, should it still go away, the reason
// says the output went first) and says on the output still open how to read
// the result.
//
// A signal ends the command: it tells the bridge which signal, so the round
// cancelled for it says so, and closes the connection.
type follower struct {
	call Call
	conn net.Conn

	mu sync.Mutex // the writes on conn after the request
	// left is the signal the command left for, once it did.
	left atomic.Pointer[os.Signal]

	out, errw *guardedOutput
}

func newFollower(call Call, conn net.Conn, out, errw io.Writer) *follower {
	f := &follower{call: call, conn: conn}
	f.out = &guardedOutput{w: out, name: "stdout", f: f}
	f.errw = &guardedOutput{w: errw, name: "stderr", f: f}
	return f
}

// say sends one word to the bridge; a connection that is gone takes none.
func (f *follower) say(word CallerWord) {
	line, err := encodeLine(word)
	if err != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = f.conn.Write(append(line, '\n'))
}

// closed is called once per output, at its first failed write.
func (f *follower) closed(g *guardedOutput) {
	f.say(CallerWord{Type: WordNote, Note: NoteOutputClosed, Stream: g.name})
	other := f.errw
	if g == f.errw {
		other = f.out
	}
	fmt.Fprintf(other, "[委托] 这条命令的 %s 被关闭了（多半是管道另一头的 head 之类先退出了）：这一轮不受影响，会照常跑到结束、记下结果，本命令也会等到结束再退出。结果用 open-agents-bridge delegate log --id %s 看。下次别把 %s 的输出接管道，重定向到文件：> /tmp/round.out 2>&1\n",
		g.name, f.call.DelegationID, f.call.Command)
}

// watch ends the command at the first signal of sigs, until stop is called.
func (f *follower) watch(sigs <-chan os.Signal) (stop func()) {
	if sigs == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-sigs:
			f.left.Store(&sig)
			f.say(CallerWord{Type: WordLeave, Cause: LeaveSignal, Signal: signalName(sig)})
			_ = f.conn.Close()
		case <-done:
		}
	}()
	return func() { close(done) }
}

// leftFor is the signal the command left for, or nil.
func (f *follower) leftFor() os.Signal {
	if p := f.left.Load(); p != nil {
		return *p
	}
	return nil
}

// leaving is the failure of a command a signal ended: what becomes of the
// round, and the code of a process the signal ended (128 + its number).
func (f *follower) leaving(sig os.Signal, fail func(int, string, ...any) error) error {
	code := ExitFailed
	if s, ok := sig.(syscall.Signal); ok {
		code = 128 + int(s)
	}
	name := signalName(sig)
	if f.call.KeepRunning {
		return fail(code, "这条命令收到 %s 退出了；这一轮按 --keep-running 继续跑，用 open-agents-bridge delegate wait --id %s 跟到结束", name, f.call.DelegationID)
	}
	return fail(code, "这条命令收到 %s 退出了，bridge 取消了这一轮（记为调用方收到终止信号）。不想因调用方退出而取消：start/send 加 --keep-running，命令走了这一轮照样跑完，再用 wait --id %s 跟", name, f.call.DelegationID)
}

func signalName(sig os.Signal) string {
	switch sig {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	}
	return "SIGTERM"
}

// guardedOutput is an output of the command that may be closed under it.
// After its first failed write it takes every write without passing it on:
// what nobody reads is not worth ending the command for.
type guardedOutput struct {
	w      io.Writer
	name   string
	f      *follower
	broken atomic.Bool
}

func (g *guardedOutput) Write(p []byte) (int, error) {
	if g.broken.Load() {
		return len(p), nil
	}
	if _, err := g.w.Write(p); err != nil {
		if g.broken.CompareAndSwap(false, true) {
			g.f.closed(g)
		}
	}
	return len(p), nil
}
