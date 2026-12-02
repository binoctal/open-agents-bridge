package protocol

import (
	"sync"
	"testing"
)

func collectUsage(a *ACPAdapter) func() []UsageStats {
	var mu sync.Mutex
	var got []UsageStats
	a.Subscribe(func(m Message) {
		if m.Type != MessageTypeUsage {
			return
		}
		if u, ok := m.Content.(UsageStats); ok {
			mu.Lock()
			got = append(got, u)
			mu.Unlock()
		}
	})
	return func() []UsageStats {
		mu.Lock()
		defer mu.Unlock()
		return append([]UsageStats(nil), got...)
	}
}

// 2026-12-02: usage_update.used (context occupancy) was booked as output
// tokens, and the real per-turn counts in PromptResponse.usage were ignored
// in favour of a chars/4 estimate.
func TestUsageUpdateIsContextNotOutput(t *testing.T) {
	a := NewACPAdapter()
	got := collectUsage(a)
	a.processSessionUpdate(map[string]interface{}{
		"sessionUpdate": "usage_update",
		"used":          float64(12956),
		"size":          float64(200000),
		"cost":          map[string]interface{}{"amount": 0.42, "currency": "USD"},
	})
	u := got()
	if len(u) != 1 {
		t.Fatalf("want 1 usage message, got %d", len(u))
	}
	if u[0].OutputTokens != 0 {
		t.Fatalf("context occupancy leaked into output tokens: %+v", u[0])
	}
	if u[0].ContextUsed != 12956 || u[0].ContextSize != 200000 {
		t.Fatalf("context fields wrong: %+v", u[0])
	}
	if u[0].CostUSD == nil || *u[0].CostUSD != 0.42 {
		t.Fatalf("cost not carried: %+v", u[0])
	}
}

func TestPromptResultUsesReportedCountsAndAccumulates(t *testing.T) {
	a := NewACPAdapter()
	got := collectUsage(a)
	a.outputTokens.Add(999) // an estimate that must be ignored once real counts exist
	turn := func(in, out, cr, cw float64) {
		a.handlePromptResult(map[string]interface{}{
			"stopReason": "end_turn",
			"usage": map[string]interface{}{
				"inputTokens": in, "outputTokens": out,
				"cachedReadTokens": cr, "cachedWriteTokens": cw,
				"totalTokens": in + out + cr + cw,
			},
		})
	}
	turn(100, 20, 5000, 300)
	turn(50, 10, 6000, 0)
	u := got()
	if len(u) != 2 {
		t.Fatalf("want 2 usage messages, got %d", len(u))
	}
	last := u[1]
	if last.Source != UsageSourceReported {
		t.Fatalf("source = %q, want reported", last.Source)
	}
	if last.InputTokens != 150 || last.OutputTokens != 30 || last.CacheRead != 11000 || last.CacheCreation != 300 {
		t.Fatalf("cumulative counts wrong: %+v", last)
	}
}

func TestPromptResultWithoutUsageFallsBackToEstimate(t *testing.T) {
	a := NewACPAdapter()
	got := collectUsage(a)
	a.inputTokens.Add(10)
	a.outputTokens.Add(40)
	a.handlePromptResult(map[string]interface{}{"stopReason": "end_turn"})
	u := got()
	if len(u) != 1 {
		t.Fatalf("want 1 usage message, got %d", len(u))
	}
	if u[0].Source != UsageSourceEstimated || u[0].InputTokens != 10 || u[0].OutputTokens != 40 {
		t.Fatalf("estimate fallback wrong: %+v", u[0])
	}
}

func TestRefusedTurnStillCountsUsage(t *testing.T) {
	a := NewACPAdapter()
	got := collectUsage(a)
	a.handlePromptResult(map[string]interface{}{
		"stopReason": "refusal",
		"usage":      map[string]interface{}{"inputTokens": float64(7), "outputTokens": float64(3)},
	})
	u := got()
	if len(u) != 1 || u[0].InputTokens != 7 || u[0].OutputTokens != 3 {
		t.Fatalf("refused turn usage lost: %+v", u)
	}
}
