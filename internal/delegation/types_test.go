package delegation

import (
	"strings"
	"testing"
)

func TestNormalizeGroupKeepsOneShortLine(t *testing.T) {
	long := strings.Repeat("属", GroupMaxRunes+3)
	for _, c := range []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"lines fold into one", "  日志\n改进\t 第一期  ", "日志 改进 第一期"},
		{"long Chinese is cut by runes", long, strings.Repeat("属", GroupMaxRunes)},
		{"short ASCII", "log improvements", "log improvements"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := NormalizeGroup(c.in); got != c.want {
				t.Errorf("NormalizeGroup(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}
