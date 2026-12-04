package delegation

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Escalation is a question the implementer handed to the commander instead of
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
	MaxEscalationChars       = 500
	MaxEscalationOptions     = 6
	MaxEscalationOptionChars = 200
)

var escalationID = regexp.MustCompile(`^Q[0-9]{1,3}$`)

// EscalationsOf reads the escalations out of an implementer's answer: the
// last json block that lists any wins. Entries without a question are left
// out; a missing or malformed id gets the next free one.
func EscalationsOf(answer string) []Escalation {
	blocks := fencedBlock.FindAllStringSubmatch(answer, -1)
	for i := len(blocks) - 1; i >= 0; i-- {
		var doc struct {
			Escalations []Escalation `json:"escalations"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(blocks[i][1])), &doc) != nil || len(doc.Escalations) == 0 {
			continue
		}
		var out []Escalation
		seen := map[string]bool{}
		for _, e := range doc.Escalations {
			question := Cut(strings.TrimSpace(e.Question), MaxEscalationChars)
			if question == "" {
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
			if len(out) == MaxEscalations {
				break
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
			return out
		}
	}
	return nil
}

func qid(n int) string { return "Q" + strconv.Itoa(n) }
