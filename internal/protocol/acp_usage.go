package protocol

// Usage sources carried on UsageStats.Source.
const (
	// UsageSourceReported: the counts came from the agent (PromptResponse.usage).
	UsageSourceReported = "reported"
	// UsageSourceEstimated: the agent never reported counts; input/output are
	// estimated from text length (chars/4) and cache counts are unknown (0).
	UsageSourceEstimated = "estimated"
)

// reportedUsage is the session-cumulative usage the agent reported.
type reportedUsage struct {
	turns       int // turns that carried a usage object
	input       int
	output      int
	cacheRead   int
	cacheWrite  int
	contextUsed int
	contextSize int
	costUSD     float64
	hasCost     bool
}

// recordTurnUsage adds one PromptResponse.usage object (per-turn counts, as
// sent by claude-agent-acp: inputTokens/outputTokens/cachedReadTokens/
// cachedWriteTokens) to the session totals. It reports whether the object
// was usable.
func (a *ACPAdapter) recordTurnUsage(raw interface{}) bool {
	u, ok := raw.(map[string]interface{})
	if !ok {
		return false
	}
	num := func(key string) (int, bool) {
		v, ok := u[key].(float64)
		if !ok || v < 0 {
			return 0, false
		}
		return int(v), true
	}
	in, okIn := num("inputTokens")
	out, okOut := num("outputTokens")
	if !okIn && !okOut {
		return false
	}
	cr, _ := num("cachedReadTokens")
	cw, _ := num("cachedWriteTokens")
	a.reportedMu.Lock()
	a.reported.turns++
	a.reported.input += in
	a.reported.output += out
	a.reported.cacheRead += cr
	a.reported.cacheWrite += cw
	a.reportedMu.Unlock()
	return true
}

// usageSnapshot returns the session-cumulative usage: the agent's own counts
// when it has reported any, the text-length estimate otherwise. Every field
// only grows over a session except ContextUsed (occupancy moves both ways).
func (a *ACPAdapter) usageSnapshot() UsageStats {
	a.reportedMu.Lock()
	r := a.reported
	a.reportedMu.Unlock()

	s := UsageStats{ContextUsed: r.contextUsed, ContextSize: r.contextSize, ContextWindow: r.contextSize}
	if r.hasCost {
		cost := r.costUSD
		s.CostUSD = &cost
	}
	if r.turns > 0 {
		s.InputTokens = r.input
		s.OutputTokens = r.output
		s.CacheRead = r.cacheRead
		s.CacheCreation = r.cacheWrite
		s.Source = UsageSourceReported
	} else {
		s.InputTokens = int(a.inputTokens.Load())
		s.OutputTokens = int(a.outputTokens.Load())
		s.Source = UsageSourceEstimated
	}
	if s.ContextSize == 0 {
		// Older readers treat contextSize as "tokens in play"; keep a value.
		s.ContextSize = s.InputTokens + s.OutputTokens
	}
	return s
}

// EstimatedOutputTokens is the session's running output estimate (text
// length / 4 of content and thought chunks), readable mid-turn.
func (a *ACPAdapter) EstimatedOutputTokens() int64 {
	return a.outputTokens.Load()
}
