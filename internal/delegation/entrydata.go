package delegation

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RunSummary is the read-time data of a delegation's rounds. Explore and
// readback rounds are counted apart from ordinary implementation rounds.
type RunSummary struct {
	Total       int `json:"total"`
	Implementer int `json:"implementer"`
	Reviewer    int `json:"reviewer"`
	Acceptor    int `json:"acceptor"`
	Explore     int `json:"explore"`
	Readback    int `json:"readback"`
	Rework      int `json:"rework"`
	// CommanderMs is the sum of the gaps between adjacent rounds: each round's
	// StartedAt minus the previous round's EndedAt. It is distinct from
	// CommanderSpan in spans.go (ADR 0011), which is derived from session transcripts.
	CommanderMs int64 `json:"commanderMs"`
	SpanMs      int64 `json:"spanMs"`
}

// summarizeRuns derives the data of rounds as they are ordered in runs.
func summarizeRuns(runs []Run) RunSummary {
	s := RunSummary{Total: len(runs)}
	var firstStarted, lastEnded *time.Time
	for i, run := range runs {
		switch {
		case run.Explore:
			s.Explore++
		case run.Readback:
			s.Readback++
		default:
			switch run.Role {
			case RoleImplementer:
				s.Implementer++
			case RoleReviewer:
				s.Reviewer++
			case RoleAcceptor:
				s.Acceptor++
			}
		}
		if run.StartedAt != nil && (firstStarted == nil || run.StartedAt.Before(*firstStarted)) {
			started := *run.StartedAt
			firstStarted = &started
		}
		if run.EndedAt != nil && (lastEnded == nil || run.EndedAt.After(*lastEnded)) {
			ended := *run.EndedAt
			lastEnded = &ended
		}
		if i == 0 {
			continue
		}
		before, after := runs[i-1], run
		if before.EndedAt != nil && after.StartedAt != nil {
			s.CommanderMs += max(after.StartedAt.Sub(*before.EndedAt).Milliseconds(), 0)
		}
	}
	s.Rework = max(s.Implementer-1, 0)
	if firstStarted != nil && lastEnded != nil {
		s.SpanMs = max(lastEnded.Sub(*firstStarted).Milliseconds(), 0)
	}
	return s
}

// runSummary reads every recorded round of a delegation and derives its data.
func (e *Entry) runSummary(delegationID string) (RunSummary, error) {
	runs, err := e.opt.Records.Runs(delegationID)
	if err != nil {
		return RunSummary{}, err
	}
	return summarizeRuns(runs), nil
}

// summaryLine is the one-line form shown before the latest log's events.
func summaryLine(s RunSummary) string {
	roles := []string{
		"实现 " + strconv.Itoa(s.Implementer),
		"评审 " + strconv.Itoa(s.Reviewer),
		"验收 " + strconv.Itoa(s.Acceptor),
	}
	if s.Explore > 0 {
		roles = append(roles, "探索 "+strconv.Itoa(s.Explore))
	}
	if s.Readback > 0 {
		roles = append(roles, "复述 "+strconv.Itoa(s.Readback))
	}
	return fmt.Sprintf("共 %d 轮（%s）· 返工 %d · 指挥者间隔 %s · 首轮起 %s",
		s.Total, strings.Join(roles, "·"), s.Rework, summaryDuration(s.CommanderMs), summaryDuration(s.SpanMs))
}

// summaryDuration writes a duration coarsely, for the data line.
func summaryDuration(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + " 秒"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + " 分"
	case d < 24*time.Hour:
		hours := int(d / time.Hour)
		minutes := int(d/time.Minute) % 60
		if minutes == 0 {
			return strconv.Itoa(hours) + " 小时"
		}
		return strconv.Itoa(hours) + " 小时 " + strconv.Itoa(minutes) + " 分"
	}
	return strconv.Itoa(int(d/(24*time.Hour))) + " 天"
}
