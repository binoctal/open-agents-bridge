package delegation

import (
	"errors"
	"fmt"
	"time"
)

// ErrArchived: an archived delegation takes no more rounds (ADR 0006).
var ErrArchived = errors.New("这个委托已经归档：工作区删了，不再接新的轮次；要接着做请重新 delegate init")

// ErrArchiveBusy: a delegation is archived only when none of its rounds is
// running or waiting in the queue.
var ErrArchiveBusy = errors.New("这个委托还有轮次在跑或在排队；等它们结束（或 delegate cancel）后再归档")

// Archiver marks a delegation archived under the lock that admits rounds, so
// no round of it can start between the check and the mark. The bridge's
// Manager is one; a round source that is not cannot archive.
type Archiver interface {
	MarkArchived(delegationID string, now time.Time, check func(Delegation) error) (Delegation, error)
}

// MarkArchived marks a delegation archived at now, unless one of its rounds
// is running or queued, or check refuses it. check runs with no round able to
// start; it is not called for a delegation archived already, which comes back
// as it is so that removing its worktrees can be finished.
func (m *Manager) MarkArchived(delegationID string, now time.Time, check func(Delegation) error) (Delegation, error) {
	m.submitMu.Lock()
	defer m.submitMu.Unlock()
	if m.busy(delegationID) {
		return Delegation{}, ErrArchiveBusy
	}
	d, err := m.opt.Store.Load(delegationID)
	if err != nil {
		return Delegation{}, err
	}
	if d.ArchivedAt != nil {
		return d, nil
	}
	if check != nil {
		if err := check(d); err != nil {
			return d, err
		}
	}
	at := now.UTC()
	d.ArchivedAt = &at
	if err := m.opt.Store.Save(d); err != nil {
		return Delegation{}, fmt.Errorf("委托记录写不了：%w", err)
	}
	return d, nil
}

// busy tells whether a round of the delegation is running or queued.
func (m *Manager) busy(delegationID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.runningOf(delegationID); j != nil && !j.isFinished() {
		return true
	}
	for _, j := range m.queue {
		if j.req.DelegationID == delegationID {
			return true
		}
	}
	return false
}

func (s managerRounds) MarkArchived(delegationID string, now time.Time, check func(Delegation) error) (Delegation, error) {
	return s.m.MarkArchived(delegationID, now, check)
}
