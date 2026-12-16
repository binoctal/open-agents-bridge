package delegation

import (
	"testing"
	"time"
)

func entryDataRun(id string, n int, role string, start, end int) Run {
	base := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	run := Run{DelegationID: id, Number: n, Role: role, Status: StatusCompleted, Finished: true}
	if start >= 0 {
		at := base.Add(time.Duration(start) * time.Minute)
		run.StartedAt = &at
	}
	if end >= 0 {
		at := base.Add(time.Duration(end) * time.Minute)
		run.EndedAt = &at
	}
	return run
}

func TestSummarizeRunsEmpty(t *testing.T) {
	if got := summarizeRuns(nil); got.Total != 0 || got.Rework != 0 {
		t.Fatalf("empty summary total/rework = %d/%d, want 0/0", got.Total, got.Rework)
	}
}

func TestSummarizeRunsCountsOrdinaryAndSpecialRounds(t *testing.T) {
	runs := []Run{
		entryDataRun("dl-a1b2c3", 1, RoleImplementer, 0, 30),
		entryDataRun("dl-a1b2c3", 2, RoleImplementer, 60, 90),
		entryDataRun("dl-a1b2c3", 3, RoleImplementer, 120, 150),
		entryDataRun("dl-a1b2c3", 4, RoleReviewer, 200, 230),
		entryDataRun("dl-a1b2c3", 5, RoleAcceptor, 240, 270),
	}
	runs[0].Explore = true
	runs[1].Readback = true

	got := summarizeRuns(runs)
	want := RunSummary{
		Total:       5,
		Implementer: 1,
		Reviewer:    1,
		Acceptor:    1,
		Explore:     1,
		Readback:    1,
		Rework:      0,
		CommanderMs: 120 * time.Minute.Milliseconds(),
		SpanMs:      270 * time.Minute.Milliseconds(),
	}
	if got != want {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
}

func TestSummarizeRunsCountsReworkAndCommanderGaps(t *testing.T) {
	runs := []Run{
		entryDataRun("dl-a1b2c3", 1, RoleImplementer, 0, 10),
		entryDataRun("dl-a1b2c3", 2, RoleReviewer, 51, 60),
		entryDataRun("dl-a1b2c3", 3, RoleImplementer, 70, 80),
		entryDataRun("dl-a1b2c3", 4, RoleAcceptor, 75, 90),
	}

	got := summarizeRuns(runs)
	if got.Total != 4 || got.Implementer != 2 || got.Reviewer != 1 || got.Acceptor != 1 || got.Explore != 0 || got.Readback != 0 {
		t.Fatalf("counts = %+v", got)
	}
	if got.Rework != 1 {
		t.Fatalf("rework = %d, want 1", got.Rework)
	}
	if got.CommanderMs != 51*time.Minute.Milliseconds() {
		t.Fatalf("commanderMs = %d, want %d", got.CommanderMs, 51*time.Minute.Milliseconds())
	}
	if got.SpanMs != 90*time.Minute.Milliseconds() {
		t.Fatalf("spanMs = %d, want %d", got.SpanMs, 90*time.Minute.Milliseconds())
	}
}

func TestSummarizeRunsSkipsGapsAndEndpointsWithMissingTimestamps(t *testing.T) {
	runs := []Run{
		entryDataRun("dl-a1b2c3", 1, RoleImplementer, 0, 10),
		entryDataRun("dl-a1b2c3", 2, RoleReviewer, 20, -1),
		entryDataRun("dl-a1b2c3", 3, RoleAcceptor, 30, 40),
	}

	got := summarizeRuns(runs)
	if got.CommanderMs != 10*time.Minute.Milliseconds() {
		t.Fatalf("commanderMs = %d, want %d", got.CommanderMs, 10*time.Minute.Milliseconds())
	}
	if got.SpanMs != 40*time.Minute.Milliseconds() {
		t.Fatalf("spanMs = %d, want %d", got.SpanMs, 40*time.Minute.Milliseconds())
	}

	noEnd := []Run{
		entryDataRun("dl-a1b2c3", 1, RoleImplementer, 0, -1),
		entryDataRun("dl-a1b2c3", 2, RoleReviewer, 20, -1),
	}
	if got := summarizeRuns(noEnd); got.SpanMs != 0 {
		t.Fatalf("spanMs without any end = %d, want 0", got.SpanMs)
	}
}

func TestSummaryLineShowsEveryCountAndBothDurations(t *testing.T) {
	line := summaryLine(RunSummary{
		Total:       7,
		Implementer: 3,
		Reviewer:    2,
		Acceptor:    1,
		Readback:    1,
		Rework:      2,
		CommanderMs: 41 * time.Minute.Milliseconds(),
		SpanMs:      3 * 24 * time.Hour.Milliseconds(),
	})
	want := "共 7 轮（实现 3·评审 2·验收 1·复述 1）· 返工 2 · 指挥者间隔 41 分 · 首轮起 3 天"
	if line != want {
		t.Fatalf("line = %q, want %q", line, want)
	}
}
