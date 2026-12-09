package delegation

import (
	"sort"
	"strings"
	"time"
)

// The attention list (ADR 0009): the delegations of this machine that wait
// for a person, with one reason each. The web's "needs me" list asks for it
// over the WS and this side answers (ADR 0016) — the list no longer goes to
// the cloud on its own. Like the stats channel it carries the id, the title,
// the reason and since when — never a question, a judgment, a command or a
// file name.

// The reasons, in the order the first one that holds is taken.
const (
	AttentionGateBlocked  = "gate_blocked"
	AttentionQuotaPaused  = "quota_paused"
	AttentionEscalation   = "escalation"
	AttentionUnverifiable = "unverifiable"
)

// MaxAttentionItems is the cap of one answer; the API refuses more.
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

// AttentionSnapshot is the data of one attention ask: the list in the shape
// the old POST body had — {items: [...]} — plus truncated when the cap
// dropped the oldest rows.
type AttentionSnapshot struct {
	Items     []AttentionItem `json:"items"`
	Truncated bool            `json:"truncated,omitempty"`
}

// Attention lists the delegations of this machine that wait for a person, as
// the answer a delegation:query carries: the same items the old uploads sent,
// asked for now instead of pushed. One answer holds at most MaxAttentionItems
// items, the newest by since. A record that cannot be read is left out; the
// rest still go.
func (m *Manager) Attention() (*AttentionSnapshot, error) {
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
		// One WS answer is one frame, so past the cap the newest stay — by
		// since, the list's own time — and the answer says the oldest were
		// dropped. The values are UTC RFC3339, so their strings compare
		// chronologically; equal times keep the id order above.
		sort.SliceStable(out, func(i, j int) bool { return out[i].Since < out[j].Since })
		out = out[len(out)-MaxAttentionItems:]
		return &AttentionSnapshot{Items: out, Truncated: true}, nil
	}
	return &AttentionSnapshot{Items: out}, nil
}
