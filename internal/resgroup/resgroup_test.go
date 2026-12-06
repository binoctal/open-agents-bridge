package resgroup

import (
	"strings"
	"testing"
)

// The caps derived from the machine (decision 3, C3): a quarter of the cores
// but never fewer than two — and never more than the machine has — and half
// the memory.
func TestDerivedCaps(t *testing.T) {
	cases := []struct {
		name            string
		cores, totalMem int
		wantCores       int
		wantMem         int
	}{
		{"a 4-core machine", 4, 32768, 2, 16384},
		{"a 32-core machine", 32, 32768, 8, 16384},
		{"a 2-core machine", 2, 8192, 2, 4096},
		{"a single core still gets one, not two", 1, 2048, 1, 1024},
		{"unknown memory caps nothing", 8, 0, 2, 0},
		{"unknown cores still get two", 0, 4096, 2, 2048},
		{"an odd core count rounds down", 6, 16384, 2, 8192},
		{"a big machine", 64, 131072, 16, 65536},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotCores, gotMem := DerivedCaps(c.cores, c.totalMem)
			if gotCores != c.wantCores || gotMem != c.wantMem {
				t.Fatalf("DerivedCaps(%d, %d) = (%d, %d), want (%d, %d)",
					c.cores, c.totalMem, gotCores, gotMem, c.wantCores, c.wantMem)
			}
		})
	}
}

// The scope names: the session's own process and each of its terminal
// commands are siblings straight under the slice, never nested (decision 2).
func TestUnitNames(t *testing.T) {
	if got := SessionUnit("abc123"); got != "oadelegation-abc123.scope" {
		t.Errorf("SessionUnit(\"abc123\") = %q", got)
	}
	if got := TerminalUnit("abc123", 7); got != "oadelegation-abc123-t7.scope" {
		t.Errorf("TerminalUnit(\"abc123\", 7) = %q", got)
	}
	if got := RunUnit(); !strings.HasPrefix(got, "oadelegation-run-") || !strings.HasSuffix(got, ".scope") {
		t.Errorf("RunUnit() = %q, want an oadelegation-run-*.scope name", got)
	}
	if DelegationSlice != "oadelegation.slice" || strings.Contains(DelegationSlice, "-") {
		t.Errorf("DelegationSlice = %q, want the dash-free slice name", DelegationSlice)
	}
}

// XDG_RUNTIME_DIR is the one variable a user systemd cannot work without:
// present it is left alone, missing it is filled in from /run/user/<uid>
// when that directory exists, and only then (decision 7, C2).
func TestBackfillXDG(t *testing.T) {
	cases := []struct {
		name    string
		env     []string
		dir     bool
		wantOK  bool
		wantAdd string
	}{
		{"already set", []string{"PATH=/bin", "XDG_RUNTIME_DIR=/run/user/5"}, true, true, ""},
		{"missing but /run/user exists", []string{"PATH=/bin"}, true, true, "XDG_RUNTIME_DIR=/run/user/5"},
		{"missing and nowhere to fill in from", []string{"PATH=/bin"}, false, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			extra, ok := backfillXDG(c.env, 5, func(string) bool { return c.dir })
			if ok != c.wantOK {
				t.Fatalf("backfillXDG ok = %v, want %v", ok, c.wantOK)
			}
			if c.wantAdd == "" {
				if len(extra) != 0 {
					t.Fatalf("backfillXDG extra = %v, want none", extra)
				}
				return
			}
			if len(extra) != 1 || extra[0] != c.wantAdd {
				t.Fatalf("backfillXDG extra = %v, want [%q]", extra, c.wantAdd)
			}
		})
	}
}

// The notice line is fixed: what the executor reads does not depend on the
// machine or the caps (decision 5). The tail script prints this very line;
// what lands at the end of the output is its own test (C4, W3).
func TestOOMNoticeLineIsFixed(t *testing.T) {
	if OOMNoticeLine != "这条命令因委托内存上限被终止，请降低并发或分批运行。" {
		t.Fatalf("OOMNoticeLine = %q", OOMNoticeLine)
	}
}
