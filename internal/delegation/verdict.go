package delegation

import (
	"encoding/json"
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

// Judgments of one criterion in an acceptance answer (the handoff protocol).
const (
	CriterionMet          = "MET"
	CriterionNotMet       = "NOT_MET"
	CriterionUnverifiable = "UNVERIFIABLE"
)

// Criterion is the judgment of one numbered criterion, as the acceptor listed
// it in the json block of its answer. The evidence stays in the answer.
type Criterion struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// MaxCriteria bounds the list a result carries.
const MaxCriteria = 50

// fencedBlock matches a fenced code block; its info string may be json or
// nothing.
var fencedBlock = regexp.MustCompile("(?s)```[ \t]*(?:json|JSON)?[ \t]*\r?\n(.*?)\r?\n[ \t]*```")

// criterionID is a criterion's number: C1, C2, …
var criterionID = regexp.MustCompile(`^C[0-9]{1,3}$`)

// CriteriaOf reads the judgments out of the last json block of an answer that
// lists criteria. Entries that are not a known id and judgment are dropped; an
// id listed twice keeps its first judgment. nil when there is no such block.
func CriteriaOf(answer string) []Criterion {
	blocks := fencedBlock.FindAllStringSubmatch(answer, -1)
	for i := len(blocks) - 1; i >= 0; i-- {
		var doc struct {
			Criteria []Criterion `json:"criteria"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(blocks[i][1])), &doc) != nil || len(doc.Criteria) == 0 {
			continue
		}
		var out []Criterion
		seen := map[string]bool{}
		for _, c := range doc.Criteria {
			id := strings.ToUpper(strings.TrimSpace(c.ID))
			status := strings.ToUpper(strings.TrimSpace(c.Status))
			if !criterionID.MatchString(id) || seen[id] {
				continue
			}
			switch status {
			case CriterionMet, CriterionNotMet, CriterionUnverifiable:
			default:
				continue
			}
			seen[id] = true
			out = append(out, Criterion{ID: id, Status: status})
			if len(out) == MaxCriteria {
				break
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// AcceptanceOf reads an acceptance answer: its verdict, the judgment of each
// criterion when the answer lists them, and a note when the two disagree.
//
// The VERDICT line decides, as before; the list only corrects it by the
// protocol's own rule, without a model: a NOT_MET makes it FAIL, and an
// answer with a list but no VERDICT line gets the verdict the list implies.
// A FAIL with no NOT_MET stays FAIL — the acceptor may have seen something
// outside the criteria — and is noted.
func AcceptanceOf(answer string) (verdict string, criteria []Criterion, note string) {
	verdict = VerdictOf(answer)
	criteria = CriteriaOf(answer)
	if len(criteria) == 0 {
		return verdict, nil, ""
	}
	var notMet []string
	for _, c := range criteria {
		if c.Status == CriterionNotMet {
			notMet = append(notMet, c.ID)
		}
	}
	implied := VerdictPass
	if len(notMet) > 0 {
		implied = VerdictFail
	}
	switch {
	case verdict == VerdictUnknown:
		return implied, criteria, "答复没有 VERDICT 行，按逐条判定推出 " + implied
	case verdict == VerdictPass && implied == VerdictFail:
		return VerdictFail, criteria, "答复写 PASS，但 " + strings.Join(notMet, "、") + " 判 NOT_MET：按协议判 FAIL"
	case verdict == VerdictFail && implied == VerdictPass:
		return verdict, criteria, "答复写 FAIL，但逐条判定里没有 NOT_MET：以 VERDICT 行为准，原因看答复"
	}
	return verdict, criteria, ""
}
