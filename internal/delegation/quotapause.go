package delegation

import (
	"errors"
	"fmt"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/quota"
)

// A round whose engine ran out of its usage budget pauses and goes on in the
// same session once the budget is back (ADR 0008).

var (
	// QuotaResumeMargin is how long after the reset the round goes on: the
	// platform's clock and this machine's are not the same.
	QuotaResumeMargin = time.Minute
	// quotaUnknownWait is how long a round waits when the engine named no
	// reset time. A test shortens it.
	quotaUnknownWait = quota.UnknownRetry
)

const (
	// MaxQuotaHits is how many times in a row a round may run into the
	// budget, with nothing done by the model in between, before it fails.
	MaxQuotaHits = 3
	// QuotaResumeMessage is what the round sends to its session once the
	// budget is back. It is the bridge's, not the commander's, so it is not
	// held to the brief check.
	QuotaResumeMessage = "额度已恢复，接着完成刚才的任务；不要重做已经完成的部分。"
	// QuotaRestartNote goes before the task when the session of a paused
	// round was lost with a bridge restart.
	QuotaRestartNote = "上一个会话因 bridge 重启丢了；工作区里已有的改动是你之前做的，先看 git diff，再接着完成下面的任务，不要重做已经完成的部分。\n\n"
	// reasonQuotaRepeated ends a round that keeps running into the budget.
	reasonQuotaRepeated = "连续 3 次撞到引擎额度上限，中间模型没有任何进展；这一轮停在这里，交还指挥者"
	// reasonQuotaLost ends a paused round whose task cannot be read back.
	reasonQuotaLost = "额度暂停的这一轮读不到原来的任务，没法续跑"
)

// QuotaPausedError refuses a round for a delegation whose round waits for
// the engine's usage budget.
type QuotaPausedError struct {
	Run      int
	ResumeAt time.Time
}

func (e *QuotaPausedError) Error() string {
	return fmt.Sprintf("额度暂停中（第 %d 轮），%s 自动续跑；要放弃这一轮用 `cancel --id`", e.Run, clockOf(e.ResumeAt))
}

// clockOf is a time as a person reads it here: the hour of today, or the day
// and hour of another day.
func clockOf(t time.Time) string {
	t = t.Local()
	now := time.Now()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("01-02 15:04")
}

// resumeAtOf is when a round that ran into the budget goes on.
func resumeAtOf(hit quota.Hit, now time.Time) time.Time {
	if !hit.Known {
		return now.Add(quotaUnknownWait)
	}
	return hit.ResetAt.Add(QuotaResumeMargin)
}

// waitQuota pauses the round until the budget is back. It returns when the
// round may go on; a cancel ends the round, and a stopping bridge leaves it
// paused for the next start.
func (r *runner) waitQuota(hit quota.Hit, reason string) {
	if r.progressed {
		r.hits = 0
	}
	r.progressed = false
	r.hits++
	if r.hits >= MaxQuotaHits {
		r.raise(StatusFailed, reasonQuotaRepeated+"（引擎原话："+reason+"）")
	}
	now := time.Now()
	resumeAt := resumeAtOf(hit, now)
	reset := hit.ResetAt
	if !hit.Known {
		reset = resumeAt
	}
	r.pauses = append(r.pauses, QuotaPause{At: now, ResetAt: reset, ResumeAt: resumeAt, Known: hit.Known})
	r.stream.Note("引擎额度用完，这一轮暂停，" + clockOf(resumeAt) + " 在同一个会话里自动续跑")

	res, run := r.collect(StatusQuotaPaused, reason, now)
	r.pausedRecord(&res, &run)
	_ = r.m.opt.Store.SaveRun(run)
	r.j.pause(fitResult(Hidden(r.m.opt.Store, res)), resumeAt)

	r.sleepUntil(resumeAt, reason)

	r.resumed(time.Now())
	r.stream.Note("额度恢复，续跑")
	if err := r.m.opt.Store.SaveRun(r.openRow()); err != nil {
		r.stream.Note("续跑的记录没能写下：" + Cut(oneLine(err.Error()), MaxEventTextChars))
	}
}

// sleepUntil waits for the resume time of a pause. A cancel ends the round;
// a stopping bridge raises the paused status, so the record keeps the pause.
func (r *runner) sleepUntil(resumeAt time.Time, reason string) {
	timer := time.NewTimer(time.Until(resumeAt))
	defer timer.Stop()
	for {
		// The bridge's stop is looked at first: a stopping bridge also asks
		// every running round to cancel.
		if r.bridgeStopping() {
			if !r.stopNoted {
				r.stopNoted = true
				r.stream.Note("bridge 正在停止，这一轮保持额度暂停；bridge 重启后到 " + clockOf(resumeAt) + " 自动续跑")
			}
			r.raise(StatusQuotaPaused, reason)
		}
		select {
		case <-r.j.cancel:
			if r.bridgeStopping() {
				continue
			}
			r.raise(StatusCancelled, r.j.whyCancel())
		default:
		}
		select {
		case <-timer.C:
			return
		case <-r.m.stopped:
		case <-r.j.cancel:
		case <-r.j.wake:
			// What a session says during the pause is dropped at resume.
		}
	}
}

// resumed closes the last pause and moves the deadline by its length.
func (r *runner) resumed(now time.Time) {
	last := &r.pauses[len(r.pauses)-1]
	at := now
	last.ResumedAt = &at
	waited := now.Sub(last.At)
	r.pausedFor += waited
	if !r.deadline.IsZero() {
		r.deadline = r.deadline.Add(waited)
	}
	r.j.resume()
}

// pausedRecord shapes the record and result of a round that waits for the
// budget: open, with the time it goes on.
func (r *runner) pausedRecord(res *Result, run *Run) {
	run.Finished = false
	run.EndedAt = nil
	if n := len(r.pauses); n > 0 {
		last := r.pauses[n-1]
		reset, resume := last.ResetAt, last.ResumeAt
		run.ResumeAt = &resume
		res.ResetAt, res.ResumeAt = &reset, &resume
	}
}

// resumeTask is what the round sends once the budget is back: one line in
// the same session, or the whole task again in a new one when the old one is
// gone.
func (r *runner) resumeTask(ls *liveSession, prompt string) (*liveSession, string) {
	_ = r.j.take(ls.id)
	if ls.sess != nil && ls.sess.Protocol != nil && ls.sess.Protocol.IsConnected() {
		ls.fail, ls.quota, ls.over, ls.stopReason, ls.busy = nil, nil, false, "", false
		return ls, QuotaResumeMessage
	}
	r.retire(ls)
	r.task = r.open(false)
	r.reused = false
	r.modelNow = r.readBack(r.task)
	return r.task, QuotaRestartNote + prompt
}

// waitRestart holds a round that an earlier bridge left paused until its
// resume time (ADR 0008).
func (r *runner) waitRestart(prior Run) {
	if prior.StartedAt != nil {
		r.started = *prior.StartedAt
	}
	r.pauses = append([]QuotaPause(nil), prior.QuotaPauses...)
	r.pausedFor = time.Duration(prior.PausedMs) * time.Millisecond
	r.hits = 1
	resumeAt := time.Now()
	if prior.ResumeAt != nil {
		resumeAt = *prior.ResumeAt
	}
	if len(r.pauses) == 0 {
		// A record without its pause still waits as one.
		r.pauses = append(r.pauses, QuotaPause{At: time.Now(), ResetAt: resumeAt, ResumeAt: resumeAt})
	}
	r.stream.Note("bridge 重启前这一轮在等额度，" + clockOf(resumeAt) + " 开新会话续跑")
	r.sleepUntil(resumeAt, prior.Reason)
	r.resumed(time.Now())
}

// pause shows the round as waiting for the budget and hands its result to
// whoever waits for the round now. The round is kept running from here on: a
// caller that leaves does not cancel it.
func (j *job) pause(res Result, resumeAt time.Time) {
	j.mu.Lock()
	j.pausing, j.kept, j.pausedRes = true, true, res
	j.seen.status = StatusQuotaPaused
	at := resumeAt
	j.seen.resumeAt = &at
	next := j.next
	j.next = make(chan struct{})
	j.mu.Unlock()
	close(next)
	// A paused round gives its place under the machine cap away.
	j.m.signal()
}

// resume shows the round as running again.
func (j *job) resume() {
	j.mu.Lock()
	j.pausing = false
	j.seen.status = StatusRunning
	j.seen.resumeAt = nil
	j.mu.Unlock()
}

// pausedNow tells whether the round waits for the budget, and until when.
func (j *job) pausedNow() (bool, time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.pausing || j.seen.resumeAt == nil {
		return false, time.Time{}
	}
	return true, *j.seen.resumeAt
}

// Paused is closed when the round waits for the usage budget: at once when it
// already does. PausedResult is then what the round came to so far.
func (t *Ticket) Paused() <-chan struct{} {
	j := t.j
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pausing {
		return closedChan
	}
	return j.next
}

// NextPause is closed when the round next starts to wait for the budget; a
// pause under way does not count.
func (t *Ticket) NextPause() <-chan struct{} {
	t.j.mu.Lock()
	defer t.j.mu.Unlock()
	return t.j.next
}

// PausedResult is the result of the round's latest pause.
func (t *Ticket) PausedResult() Result {
	t.j.mu.Lock()
	defer t.j.mu.Unlock()
	return t.j.pausedRes
}

var closedChan = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// Current returns the delegation's round that has not ended — the running
// one, else the first queued — or nil.
func (m *Manager) Current(delegationID string) *Ticket {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.runningOf(delegationID); j != nil && !j.isFinished() {
		return &Ticket{j}
	}
	for _, j := range m.queue {
		if j.req.DelegationID == delegationID {
			return &Ticket{j}
		}
	}
	return nil
}

// LastResult is the result of the delegation's latest round.
func (m *Manager) LastResult(delegationID string) (Result, error) {
	runs, err := m.opt.Store.Runs(delegationID)
	if err != nil {
		return Result{}, err
	}
	if len(runs) == 0 {
		return Result{}, ErrNoRounds
	}
	last := runs[0]
	for _, run := range runs {
		if run.Number > last.Number {
			last = run
		}
	}
	return fitResult(Hidden(m.opt.Store, m.resultOf(last))), nil
}

// pausedRound returns the delegation's round that waits for the budget —
// running, or queued after a bridge restart — with its resume time.
// Called with m.mu held.
func (m *Manager) pausedRound(delegationID string) (*job, time.Time) {
	if j := m.runningOf(delegationID); j != nil {
		if ok, at := j.pausedNow(); ok {
			return j, at
		}
	}
	for _, j := range m.queue {
		if j.req.DelegationID == delegationID {
			if ok, at := j.pausedNow(); ok {
				return j, at
			}
		}
	}
	return nil, time.Time{}
}

// resumePaused queues again the rounds an earlier bridge left waiting for
// the budget (ADR 0008). They keep their number and request id, and go on
// on a new session at their resume time.
func (m *Manager) resumePaused() error {
	list, err := m.opt.Store.List()
	if err != nil {
		return err
	}
	for _, d := range list {
		runs, err := m.opt.Store.Runs(d.ID)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.Status != StatusQuotaPaused || run.Finished {
				continue
			}
			prompt, err := m.opt.Store.ReadPrompt(d.ID, run.Number)
			if err != nil || prompt == "" || d.ArchivedAt != nil {
				now := time.Now()
				run.Status, run.Reason, run.EndedAt, run.Finished = StatusInterrupted, reasonQuotaLost, &now, true
				run.ResumeAt = nil
				if err := m.opt.Store.SaveRun(run); err != nil {
					return err
				}
				continue
			}
			prior := run
			req := Request{
				DelegationID: d.ID, Role: run.Role, Message: prompt, RequestID: run.RequestID,
				Source: run.Source, Explore: run.Explore, Readback: run.Readback,
				KeepRunning: true, resume: &prior,
			}
			j := newJob(m, req, run.Number)
			j.lane, j.locks = laneOf(d), locksOf(d)
			res := m.resultOf(run)
			resumeAt := time.Now()
			if run.ResumeAt != nil {
				resumeAt = *run.ResumeAt
			}
			j.pausing, j.kept, j.pausedRes = true, true, fitResult(Hidden(m.opt.Store, res))
			j.seen.status = StatusQuotaPaused
			j.seen.resumeAt = &resumeAt
			m.queue = append(m.queue, j)
			if run.RequestID != "" {
				m.remember(d.ID+"/"+run.RequestID, j)
			}
		}
	}
	return nil
}

// ErrNoRounds answers `wait` for a delegation that never ran a round.
var ErrNoRounds = errors.New("这个委托还没有跑过任何一轮")
