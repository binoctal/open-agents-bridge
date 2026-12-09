package delegation

import (
	"fmt"
	"testing"
	"time"
)

func attnTime(min int) *time.Time {
	t := time.Date(2026, 12, 5, 10, min, 0, 0, time.UTC)
	return &t
}

func endedRun(n int, role string, end int) Run {
	return Run{Number: n, Role: role, Status: StatusCompleted, Finished: true, EndedAt: attnTime(end)}
}

func TestAttentionReasons(t *testing.T) {
	d := Delegation{ID: "dl-abc123", Name: "fix", Title: "修登录"}
	unverifiable := endedRun(2, RoleAcceptor, 5)
	unverifiable.Criteria = []Criterion{{ID: "C1", Status: CriterionMet}, {ID: "C2", Status: CriterionUnverifiable}}
	escalated := endedRun(1, RoleImplementer, 3)
	escalated.Escalations = []Escalation{{ID: "Q1", Question: "用哪个库？"}}
	paused := Run{Number: 3, Role: RoleImplementer, Status: StatusQuotaPaused,
		QuotaPauses: []QuotaPause{{At: *attnTime(7)}}}
	running := Run{Number: 3, Role: RoleImplementer, Status: StatusRunning}

	cases := []struct {
		name   string
		runs   []Run
		reason string
		since  string
	}{
		{"nothing waits", []Run{endedRun(1, RoleImplementer, 1)}, "", ""},
		{"escalation", []Run{escalated}, AttentionEscalation, "2026-12-05T10:03:00Z"},
		{"unverifiable", []Run{escalated, unverifiable}, AttentionUnverifiable, "2026-12-05T10:05:00Z"},
		{"a running round takes it over", []Run{escalated, unverifiable, running}, "", ""},
		{"quota paused", []Run{escalated, unverifiable, paused}, AttentionQuotaPaused, "2026-12-05T10:07:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item, ok := attentionOf(d, tc.runs, DefaultReworkLimit)
			if tc.reason == "" {
				if ok {
					t.Fatalf("got %+v, want nothing", item)
				}
				return
			}
			if !ok || item.Reason != tc.reason || item.Since != tc.since || item.Title != "修登录" {
				t.Fatalf("got %+v ok=%v, want %s since %s", item, ok, tc.reason, tc.since)
			}
		})
	}
}

func TestAttentionGateBlockedComesFirst(t *testing.T) {
	d := Delegation{ID: "dl-abc123", Name: "fix"}
	var runs []Run
	for i := 1; i <= DefaultReworkLimit+1; i++ {
		r := endedRun(i, RoleAcceptor, i)
		fail := VerdictFail
		r.Verdict = &fail
		r.Criteria = []Criterion{{ID: "C1", Status: CriterionUnverifiable}}
		runs = append(runs, r)
	}
	item, ok := attentionOf(d, runs, DefaultReworkLimit)
	if !ok || item.Reason != AttentionGateBlocked || item.Title != "fix" {
		t.Fatalf("got %+v ok=%v", item, ok)
	}
	// An unlock after the failures releases it.
	d.Unlocks = []Unlock{{At: *attnTime(30), Origin: UnlockOriginUser}}
	if item, ok := attentionOf(d, runs, DefaultReworkLimit); ok && item.Reason == AttentionGateBlocked {
		t.Fatalf("still blocked after unlock: %+v", item)
	}
}

// One answer is one WS frame: past the cap the newest items stay — by since,
// the list's own time — and the answer says the oldest were dropped, the way
// the stats and spans answers do.
func TestAttentionKeepsTheNewestPastTheCap(t *testing.T) {
	store := NewStore(t.TempDir())
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	for i := 0; i <= MaxAttentionItems; i++ {
		id := fmt.Sprintf("dl-at%04d", i)
		end := base.Add(time.Duration(i) * time.Minute)
		if err := store.Create(Delegation{ID: id, Name: "cap", CreatedAt: end.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		run := Run{DelegationID: id, Number: 1, Role: RoleImplementer,
			Status: StatusCompleted, Finished: true, EndedAt: &end,
			Escalations: []Escalation{{ID: "Q1"}}}
		if err := store.SaveRun(run); err != nil {
			t.Fatal(err)
		}
	}
	m := &Manager{opt: Options{Store: store}}

	snap, err := m.Attention()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Items) != MaxAttentionItems {
		t.Fatalf("items = %d, want the cap %d", len(snap.Items), MaxAttentionItems)
	}
	if !snap.Truncated {
		t.Fatal("an answer over the cap must carry truncated")
	}
	seen := map[string]bool{}
	for _, item := range snap.Items {
		seen[item.DelegationID] = true
	}
	if seen["dl-at0000"] {
		t.Fatalf("the oldest item survived the cap: %+v", snap.Items)
	}
	for _, want := range []string{"dl-at0001", fmt.Sprintf("dl-at%04d", MaxAttentionItems)} {
		if !seen[want] {
			t.Fatalf("the newest items must survive the cap; %s missing", want)
		}
	}
}

func TestAttentionMergedAndArchived(t *testing.T) {
	escalated := endedRun(1, RoleImplementer, 3)
	escalated.Escalations = []Escalation{{ID: "Q1"}}
	d := Delegation{ID: "dl-abc123", Name: "fix", MergedAt: attnTime(4)}
	if item, ok := attentionOf(d, []Run{escalated}, DefaultReworkLimit); ok {
		t.Fatalf("a round before the merge still counts: %+v", item)
	}
	later := endedRun(2, RoleImplementer, 9)
	later.Escalations = []Escalation{{ID: "Q2"}}
	if _, ok := attentionOf(d, []Run{escalated, later}, DefaultReworkLimit); !ok {
		t.Fatal("a round after the merge must count")
	}
	d.ArchivedAt = attnTime(10)
	if _, ok := attentionOf(d, []Run{escalated, later}, DefaultReworkLimit); ok {
		t.Fatal("an archived delegation never waits")
	}
}
