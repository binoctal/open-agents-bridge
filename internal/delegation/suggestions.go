package delegation

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Suggestion is one non-binding improvement note a reviewer listed in the
// json block of its answer. The bridge records it; it never injects it into
// a later round.
type Suggestion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

const (
	// MaxSuggestions bounds the list a result carries.
	MaxSuggestions = 10
	// MaxSuggestionTextRunes bounds one suggestion in the record.
	MaxSuggestionTextRunes = 500
	// StatusSuggestionTextRunes is the shorter one-line form `status` shows.
	StatusSuggestionTextRunes = 120
)

// suggestionID is a suggestion's number: S1, S2, … S99.
var suggestionID = regexp.MustCompile(`^S[1-9][0-9]?$`)

// SuggestionsOf reads the suggestions out of the last json block of an answer
// that has a suggestions key. Entries with a bad id, empty text or a repeated
// id are dropped; a repeated id keeps its first text. Long text is cut at the
// record bound. nil when there is no such block or no usable entry.
func SuggestionsOf(answer string) []Suggestion {
	blocks := fencedBlock.FindAllStringSubmatch(answer, -1)
	for i := len(blocks) - 1; i >= 0; i-- {
		var doc struct {
			Suggestions *[]Suggestion `json:"suggestions"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(blocks[i][1])), &doc) != nil || doc.Suggestions == nil {
			continue
		}
		var out []Suggestion
		seen := map[string]bool{}
		for _, s := range *doc.Suggestions {
			id := strings.TrimSpace(s.ID)
			text := strings.TrimSpace(s.Text)
			if !suggestionID.MatchString(id) || text == "" || seen[id] {
				continue
			}
			text = Cut(text, MaxSuggestionTextRunes)
			seen[id] = true
			out = append(out, Suggestion{ID: id, Text: text})
			if len(out) == MaxSuggestions {
				break
			}
		}
		return out
	}
	return nil
}

// StatusSuggestions shapes the latest reviewer suggestions for the JSON
// snapshot: whitespace inside the text is flattened, and the text is cut to
// one short line.
func StatusSuggestions(suggestions []Suggestion) []Suggestion {
	if len(suggestions) == 0 {
		return nil
	}
	out := make([]Suggestion, 0, len(suggestions))
	for _, s := range suggestions {
		text := strings.Join(strings.Fields(s.Text), " ")
		if utf8.RuneCountInString(text) > StatusSuggestionTextRunes {
			text = Cut(text, StatusSuggestionTextRunes-utf8.RuneCountInString(TruncatedMark))
		}
		out = append(out, Suggestion{ID: s.ID, Text: text})
	}
	return out
}
