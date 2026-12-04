package quota

import (
	"testing"
	"time"
)

// glmSample is the error a real GLM coding plan session reported on
// 2026-12-04 when its five-hour budget ran out (JSON-RPC error path).
const glmSample = "Internal error: API Error: Request rejected (429) · [1308][已达到 5 小时的使用上限。您的限额将在 2026-12-04 15:31:24 重置。][20261204144838af670bf182ad4067]"

func TestClassifyGLMSample(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 4, 14, 48, 38, 0, loc)
	hit, ok := Classify(glmSample, now, loc)
	if !ok {
		t.Fatal("the GLM sample was not recognised")
	}
	want := time.Date(2026, 12, 4, 15, 31, 24, 0, loc)
	if !hit.ResetAt.Equal(want) || !hit.Known {
		t.Fatalf("resetAt = %v (known %v), want %v", hit.ResetAt, hit.Known, want)
	}
}

func TestClassifyClaudeEpoch(t *testing.T) {
	now := time.Unix(1764900000, 0)
	hit, ok := Classify("Claude AI usage limit reached|1764903600", now, time.UTC)
	if !ok || !hit.Known || hit.ResetAt.Unix() != 1764903600 {
		t.Fatalf("got %+v %v", hit, ok)
	}
}

func TestClassifyClaudeWithoutTime(t *testing.T) {
	now := time.Unix(1764900000, 0)
	hit, ok := Classify("You've hit your limit · resets 3pm (Asia/Shanghai)", now, time.UTC)
	if !ok || hit.Known || !hit.ResetAt.Equal(now.Add(UnknownRetry)) {
		t.Fatalf("got %+v %v", hit, ok)
	}
}

func TestClassifyMisses(t *testing.T) {
	now := time.Now()
	for _, text := range []string{
		"",
		"Request rejected (429) · rate limited, try again",
		"已达到 5 小时的使用上限", // no 429: could be quoted text
		"API Error: 401 OAuth token has expired",
		"the docs mention usage limit somewhere",
	} {
		if _, ok := Classify(text, now, time.UTC); ok {
			t.Errorf("%q was taken for a quota hit", text)
		}
	}
}

func TestClassifyResetInThePastFallsBack(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 4, 16, 0, 0, 0, loc)
	hit, ok := Classify(glmSample, now, loc)
	if !ok {
		t.Fatal("not recognised")
	}
	if !hit.ResetAt.Equal(now.Add(UnknownRetry)) || hit.Known {
		t.Fatalf("a reset time already past must fall back, got %+v", hit)
	}
}
