package delegation

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// The attention list (ADR 0009): the delegations of this machine that wait
// for a person, with one reason each. It goes to the cloud so the web's
// "needs me" list shows them even when this bridge is offline. Like the
// stats channel it carries the id, the title, the reason and since when —
// never a question, a judgment, a command or a file name.

// The reasons, in the order the first one that holds is taken.
const (
	AttentionGateBlocked  = "gate_blocked"
	AttentionQuotaPaused  = "quota_paused"
	AttentionEscalation   = "escalation"
	AttentionUnverifiable = "unverifiable"
)

// AttentionPath is the device-token route the list goes to.
const AttentionPath = "/api/bridge/delegation-attention"

// MaxAttentionItems is the cap of one report; the API refuses more.
const MaxAttentionItems = 200

// AttentionItem is one delegation that waits for a person.
type AttentionItem struct {
	DelegationID string `json:"delegationId"`
	Title        string `json:"title"`
	Reason       string `json:"reason"`
	Since        string `json:"since"`
}

// attentionOf says whether a delegation waits for a person, and why.
func attentionOf(d Delegation, runs []Run, limit int) (AttentionItem, bool) {
	if d.ArchivedAt != nil {
		return AttentionItem{}, false
	}
	item := AttentionItem{DelegationID: d.ID, Title: attentionTitle(d)}
	at := func(reason string, since time.Time) (AttentionItem, bool) {
		item.Reason = reason
		item.Since = since.UTC().Format(time.RFC3339)
		return item, true
	}

	// Rounds that ended before a merge are done with: the person already
	// decided on them.
	var live []Run
	for _, run := range runs {
		if d.MergedAt != nil && run.EndedAt != nil && !run.EndedAt.After(*d.MergedAt) {
			continue
		}
		live = append(live, run)
	}
	sort.Slice(live, func(i, j int) bool { return live[i].Number < live[j].Number })

	if g := gateOf(d, runs, limit); g.Blocked {
		since := time.Time{}
		for _, run := range runs {
			if run.Finished && run.EndedAt != nil && run.EndedAt.After(since) {
				since = *run.EndedAt
			}
		}
		return at(AttentionGateBlocked, since)
	}

	var last *Run
	busy := false
	for i := range live {
		run := &live[i]
		if run.Status == StatusQuotaPaused {
			since := time.Now()
			if n := len(run.QuotaPauses); n > 0 {
				since = run.QuotaPauses[n-1].At
			}
			return at(AttentionQuotaPaused, since)
		}
		if !run.Finished {
			busy = true
			continue
		}
		if run.EndedAt != nil {
			last = run
		}
	}
	if busy || last == nil {
		return AttentionItem{}, false
	}
	if last.Role == RoleImplementer && len(last.Escalations) > 0 {
		return at(AttentionEscalation, *last.EndedAt)
	}
	if last.Role == RoleAcceptor && last.Status == StatusCompleted {
		for _, c := range last.Criteria {
			if c.Status == CriterionUnverifiable {
				return at(AttentionUnverifiable, *last.EndedAt)
			}
		}
	}
	return AttentionItem{}, false
}

func attentionTitle(d Delegation) string {
	if t := strings.TrimSpace(d.Title); t != "" {
		return cutRunes(t, TitleMaxRunes)
	}
	return cutRunes(d.Name, maxStatName)
}

// Attention lists the delegations of this machine that wait for a person.
// A record that cannot be read is left out; the rest still go.
func (m *Manager) Attention() ([]AttentionItem, error) {
	list, err := m.opt.Store.List()
	if err != nil && len(list) == 0 {
		return nil, err
	}
	out := []AttentionItem{}
	for _, d := range list {
		if d.ArchivedAt != nil {
			continue
		}
		runs, err := m.opt.Store.Runs(d.ID)
		if err != nil {
			continue
		}
		if item, ok := attentionOf(d, runs, m.reworkLimit()); ok {
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DelegationID < out[j].DelegationID })
	if len(out) > MaxAttentionItems {
		out = out[:MaxAttentionItems]
	}
	return out, nil
}

// AttentionReporter sends the attention list when it changed since the last
// report the cloud took.
type AttentionReporter struct {
	List  func() ([]AttentionItem, error)
	Post  StatPoster
	Ready func() error

	mu   sync.Mutex
	sent string
	have bool
}

// Report sends the list unless the cloud already has this one.
func (r *AttentionReporter) Report() error {
	items, err := r.List()
	if err != nil {
		return err
	}
	if items == nil {
		items = []AttentionItem{} // "items": [] clears; null would be refused
	}
	sig := attentionSignature(items)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.have && sig == r.sent {
		return nil
	}
	if r.Ready != nil {
		if err := r.Ready(); err != nil {
			return err
		}
	}
	body, status, err := r.Post.PostWithStatusTimeout(AttentionPath, map[string]any{"items": items}, StatsPostTimeout)
	if err != nil && status == 0 {
		return err
	}
	if status < 200 || status >= 300 {
		return &StatsError{Status: status, Body: cutRunes(string(body), 200)}
	}
	r.sent, r.have = sig, true
	return nil
}

func attentionSignature(items []AttentionItem) string {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(it.DelegationID + "|" + it.Reason + "|" + it.Since + "|" + it.Title + "\n")
	}
	return b.String()
}
