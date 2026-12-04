// Package quota recognises an engine reporting that its usage budget ran out
// (ADR 0008). Delegated rounds and ordinary sessions share it: only the error
// an engine reports is classified, never what the model or a tool printed.
package quota

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Code is the error code a quota hit carries on session:error.
const Code = "QUOTA_EXHAUSTED"

// UnknownRetry is how long after a hit a retry waits when the engine named
// no reset time.
const UnknownRetry = 15 * time.Minute

// Hit is a recognised quota error.
type Hit struct {
	// ResetAt is when the budget comes back: the engine's own time, or
	// UnknownRetry from the hit when it named none.
	ResetAt time.Time
	// Known tells whether ResetAt came from the engine.
	Known bool
}

var (
	// glmPlatformMarks go with an HTTP 429 on GLM and other platforms that
	// speak the Anthropic interface.
	glmPlatformMarks = []string{"[1308]", "使用上限", "usage limit"}
	// claudeMarks are Claude subscription limits; they never come with a
	// status code in the text.
	claudeMarks = []string{"you've hit your", "you've reached your", "usage limit reached|"}

	glmReset    = regexp.MustCompile(`将在\s*(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})\s*重置`)
	claudeEpoch = regexp.MustCompile(`\|(\d{10})\b`)
)

// Classify tells whether text is an engine's quota error and when the quota
// resets. A GLM time has no zone and is read in loc, this machine's zone. A
// reset time that is not after now is not believed.
func Classify(text string, now time.Time, loc *time.Location) (Hit, bool) {
	if !matches(text) {
		return Hit{}, false
	}
	if loc == nil {
		loc = time.Local
	}
	if at, ok := resetOf(text, loc); ok && at.After(now) {
		return Hit{ResetAt: at, Known: true}, true
	}
	return Hit{ResetAt: now.Add(UnknownRetry)}, true
}

func matches(text string) bool {
	lower := strings.ToLower(text)
	if strings.Contains(text, "(429)") {
		for _, mark := range glmPlatformMarks {
			if strings.Contains(lower, strings.ToLower(mark)) {
				return true
			}
		}
	}
	for _, mark := range claudeMarks {
		if strings.Contains(lower, mark) {
			return true
		}
	}
	return false
}

func resetOf(text string, loc *time.Location) (time.Time, bool) {
	if m := glmReset.FindStringSubmatch(text); m != nil {
		if at, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], loc); err == nil {
			return at, true
		}
	}
	if m := claudeEpoch.FindStringSubmatch(text); m != nil {
		if sec, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return time.Unix(sec, 0), true
		}
	}
	return time.Time{}, false
}
