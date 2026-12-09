package pairwords

import (
	"regexp"
	"testing"
)

// wordFormat is the shape every entry must have: 2-10 lowercase letters.
var wordFormat = regexp.MustCompile(`^[a-z]{2,10}$`)

// The list has exactly 256 entries, every one of them 2-10 lowercase letters.
func TestListHas256FormattedWords(t *testing.T) {
	if len(words) != 256 {
		t.Fatalf("%d words, not 256", len(words))
	}
	if Count != len(words) {
		t.Fatalf("Count says %d, the list has %d", Count, len(words))
	}
	for _, w := range words {
		if !wordFormat.MatchString(w) {
			t.Errorf("%q is not 2-10 lowercase letters", w)
		}
	}
}

// No word appears twice.
func TestListHasNoDuplicates(t *testing.T) {
	seen := make(map[string]bool, len(words))
	for _, w := range words {
		if seen[w] {
			t.Errorf("%q appears more than once", w)
		}
		seen[w] = true
	}
}

// No two words are one edit apart: a mistyped or misread word must not turn
// into another entry of the list, or the person comparing terminal and web
// page could confirm the wrong phrase.
func TestListHasNoConfusablePairs(t *testing.T) {
	for i := 0; i < len(words); i++ {
		for j := i + 1; j < len(words); j++ {
			if editDistance(words[i], words[j]) < 2 {
				t.Errorf("%q and %q are one edit apart", words[i], words[j])
			}
		}
	}
}

// Pick returns distinct words from the list, run after run.
func TestPickReturnsDistinctListWords(t *testing.T) {
	inList := make(map[string]bool, len(words))
	for _, w := range words {
		inList[w] = true
	}
	for run := 0; run < 50; run++ {
		got, err := Pick(4)
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		if len(got) != 4 {
			t.Fatalf("%d words, not 4", len(got))
		}
		seen := make(map[string]bool, 4)
		for _, w := range got {
			if !inList[w] {
				t.Fatalf("%q is not in the list", w)
			}
			if seen[w] {
				t.Fatalf("%q picked twice in %v", w, got)
			}
			seen[w] = true
		}
	}
}

// Pick refuses sizes the list cannot satisfy.
func TestPickRefusesBadCounts(t *testing.T) {
	for _, n := range []int{0, -1, 257} {
		if got, err := Pick(n); err == nil {
			t.Errorf("Pick(%d) returned %v without an error", n, got)
		}
	}
}

// editDistance is the Levenshtein distance between two words.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := 0; j <= len(b); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
