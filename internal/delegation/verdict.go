package delegation

import (
	"regexp"
	"strings"
)

// verdictLine matches the conclusion of an acceptance answer. The acceptance
// template asks for `VERDICT: PASS` or `VERDICT: FAIL` on a line of its own;
// a full-width colon and stray spaces are read alike. The case is ignored.
var verdictLine = regexp.MustCompile(`(?i)VERDICT\s*[:：]\s*(PASS|FAIL)\b`)

// VerdictOf reads the verdict out of an answer: the last match wins, so a
// template's own wording earlier in the text cannot decide. No match is
// "unknown" — the main session reads the full answer and judges itself; the
// bridge calls no model for it.
func VerdictOf(answer string) string {
	matches := verdictLine.FindAllStringSubmatch(answer, -1)
	if len(matches) == 0 {
		return VerdictUnknown
	}
	return strings.ToUpper(matches[len(matches)-1][1])
}
