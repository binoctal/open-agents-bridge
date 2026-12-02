package delegation

import (
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// An early text-length estimate can be larger than the real counts that
// follow; max() must not keep it.
func TestTakeUsageRealCountsReplaceEstimate(t *testing.T) {
	ls := &liveSession{}
	r := &runner{task: ls}
	take := func(u protocol.UsageStats) {
		r.takeUsage(ls, protocol.Message{Type: protocol.MessageTypeUsage, Content: u})
	}
	cost := 0.5
	take(protocol.UsageStats{InputTokens: 900, OutputTokens: 900, Source: protocol.UsageSourceEstimated})
	take(protocol.UsageStats{InputTokens: 100, OutputTokens: 20, CacheRead: 5000, Source: protocol.UsageSourceReported})
	take(protocol.UsageStats{ContextUsed: 4000, ContextSize: 200000, CostUSD: &cost, InputTokens: 100, OutputTokens: 20, CacheRead: 5000, Source: protocol.UsageSourceReported})
	take(protocol.UsageStats{InputTokens: 5000, OutputTokens: 5000, Source: protocol.UsageSourceEstimated}) // never overrides
	if r.usage.InputTokens != 100 || r.usage.OutputTokens != 20 || r.usage.CacheRead != 5000 {
		t.Fatalf("counts = %+v", r.usage)
	}
	if r.usage.Source != protocol.UsageSourceReported || r.usage.ContextUsed != 4000 || r.usage.CostUSD == nil || *r.usage.CostUSD != 0.5 {
		t.Fatalf("source/context/cost = %+v", r.usage)
	}
}
