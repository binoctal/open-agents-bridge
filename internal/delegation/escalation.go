package delegation

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Escalation is a question a round handed to the commander instead of
// guessing (proposal 5): a decision about scope, an ambiguous requirement, a
// choice between designs. It is read from the json block of the answer:
//
//	```json
//	{"escalations":[{"id":"Q1","question":"…","options":["A …","B …"]}]}
//	```
type Escalation struct {
	ID       string   `json:"id"`
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
}

// Bounds of what a result carries.
const (
	MaxEscalations           = 10
	maxExploreEscalations    = 2
	MaxEscalationChars       = 500
	MaxEscalationOptions     = 6
	MaxEscalationOptionChars = 200
)

var escalationID = regexp.MustCompile(`^Q[0-9]{1,3}$`)

// EscalationsOf reads the escalations out of an answer at the usual cap.
// Entries without a question are left out; a missing or malformed id gets the
// next free one.
func EscalationsOf(answer string) []Escalation {
	out, _ := escalationsOf(answer, MaxEscalations)
	return out
}

// escalationsOf reads the last json block that lists any escalations, keeping
// at most max of them. dropped is how many entries with a question did not
// fit.
func escalationsOf(answer string, max int) (out []Escalation, dropped int) {
	blocks := fencedBlock.FindAllStringSubmatch(answer, -1)
	for i := len(blocks) - 1; i >= 0; i-- {
		var doc struct {
			Escalations []Escalation `json:"escalations"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(blocks[i][1])), &doc) != nil || len(doc.Escalations) == 0 {
			continue
		}
		seen := map[string]bool{}
		for _, e := range doc.Escalations {
			question := Cut(strings.TrimSpace(e.Question), MaxEscalationChars)
			if question == "" {
				continue
			}
			if len(out) == max {
				dropped++
				continue
			}
			id := strings.ToUpper(strings.TrimSpace(e.ID))
			if !escalationID.MatchString(id) || seen[id] {
				id = ""
			}
			var options []string
			for _, o := range e.Options {
				if o = strings.TrimSpace(o); o != "" && len(options) < MaxEscalationOptions {
					options = append(options, Cut(o, MaxEscalationOptionChars))
				}
			}
			out = append(out, Escalation{ID: id, Question: question, Options: options})
			if id != "" {
				seen[id] = true
			}
		}
		next := 1
		for k := range out {
			if out[k].ID != "" {
				continue
			}
			for seen[qid(next)] {
				next++
			}
			out[k].ID = qid(next)
			seen[out[k].ID] = true
		}
		if len(out) > 0 {
			return out, dropped
		}
	}
	return nil, 0
}

func qid(n int) string { return "Q" + strconv.Itoa(n) }
