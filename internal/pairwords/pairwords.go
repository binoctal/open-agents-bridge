// Package pairwords holds the fixed English word list of the login pairing
// fingerprint (ADR 0014 decision 4): `open-agents-bridge login` picks 4 words
// with crypto/rand, the terminal prints them, and the web authorization page
// shows the same 4 words, so the person can check that the approval they are
// clicking belongs to the terminal in front of them.
//
// The list is exactly 256 words (2^8) of 2-10 lowercase letters, curated so
// that no two words are one edit apart: a word mistyped or misread is far more
// likely to leave the list than to land on another entry. Offensive words are
// excluded by curation; count, format, uniqueness and edit distance are
// guarded by tests.
package pairwords

import (
	"crypto/rand"
	"fmt"
	"math/big"
)

// words is the fixed list. 32 rows of 8; pairwords_test.go pins the count,
// the format and the minimum edit distance between any two entries.
var words = []string{
	"amber", "anchor", "apple", "arrow", "atlas", "autumn", "ballad", "badge",
	"bamboo", "banana", "basket", "beacon", "beetle", "bell", "berry", "birch",
	"bison", "blanket", "blossom", "bobcat", "bonfire", "bottle", "boulder", "bracket",
	"branch", "brass", "bread", "brick", "bronze", "brook", "bucket", "buffalo",
	"bugle", "bundle", "burrow", "butter", "cabin", "cactus", "camera", "campfire",
	"candle", "canoe", "canyon", "cargo", "carpet", "carrot", "cascade", "castle",
	"cedar", "cello", "chalice", "charm", "cheese", "cherry", "chess", "chili",
	"chime", "choir", "cider", "cinema", "circle", "citrus", "clamp", "cliff",
	"cloak", "clover", "cobalt", "cocoa", "comet", "compass", "copper", "coral",
	"cotton", "cougar", "coyote", "crane", "crayon", "creek", "cricket", "crown",
	"crystal", "cuckoo", "cupcake", "curtain", "cyclone", "daisy", "dandelion", "dawn",
	"delta", "denim", "desert", "diamond", "diesel", "dingo", "dinosaur", "ditch",
	"dolphin", "domino", "donkey", "dragon", "drum", "dune", "dusk", "eagle",
	"earth", "easel", "echo", "eclipse", "elder", "elk", "emerald", "engine",
	"falcon", "feather", "fern", "fiddle", "fig", "finch", "flame", "flint",
	"float", "flower", "flute", "forest", "fossil", "fountain", "fox", "frost",
	"gadget", "galaxy", "garage", "garlic", "gazelle", "gecko", "gem", "giant",
	"ginger", "glacier", "glider", "gondola", "glove", "goblet", "gold", "gopher",
	"gorge", "granite", "grizzly", "gravity", "gravel", "grotto", "guitar", "gulf",
	"hamlet", "hammer", "hamster", "harbor", "hatchet", "hazel", "helmet", "hinge",
	"hive", "honey", "hornet", "horizon", "hostel", "hurdle", "iceberg", "igloo",
	"indigo", "iron", "island", "ivory", "jacket", "jaguar", "jasmine", "jar",
	"jackal", "jellyfish", "jewel", "jigsaw", "journey", "jubilee", "jersey", "jungle",
	"juniper", "kayak", "kernel", "kettle", "keyboard", "kilt", "kingfisher", "kiwi",
	"koala", "lace", "ladder", "lagoon", "lantern", "lattice", "laurel", "lava",
	"leaf", "lemon", "lentil", "leopard", "liberty", "lichen", "lilac", "lily",
	"limestone", "linen", "lion", "lizard", "lobster", "locket", "locomotive", "lotus",
	"lumber", "lunar", "lynx", "magnet", "mahogany", "maize", "mango", "maple",
	"marble", "marigold", "marlin", "marsh", "meadow", "medley", "mercury", "meteor",
	"mineral", "mirror", "mist", "mitten", "moat", "monarch", "moonlight", "morning",
	"mosaic", "monastery", "moss", "muffin", "mulberry", "muscle", "museum", "mustang",
	"nectar", "needle", "nickel", "nimbus", "oasis", "ocean", "octopus", "orchard",
}

// Count is the size of the fixed list.
const Count = 256

// List returns a copy of the fixed word list.
func List() []string {
	out := make([]string, len(words))
	copy(out, words)
	return out
}

// Pick returns n distinct words chosen uniformly with crypto/rand. Words are
// drawn without replacement so the printed phrase never repeats a word.
func Pick(n int) ([]string, error) {
	if n < 1 || n > len(words) {
		return nil, fmt.Errorf("pick %d words from a list of %d", n, len(words))
	}
	pool := make([]string, len(words))
	copy(pool, words)
	picked := make([]string, 0, n)
	for remaining := len(pool); len(picked) < n; remaining-- {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(remaining)))
		if err != nil {
			return nil, fmt.Errorf("random pick: %w", err)
		}
		k := int(j.Int64())
		picked = append(picked, pool[k])
		pool[k] = pool[remaining-1]
		pool = pool[:remaining-1]
	}
	return picked, nil
}
