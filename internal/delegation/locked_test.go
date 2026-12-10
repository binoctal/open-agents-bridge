package delegation

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The locked-decisions registry (ADR 0018 §1): strict parsing that fails
// closed, glob matching pinned to its documented edges, and the integrity
// snapshot over the registry's original bytes.

func writeLockedRegistry(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	sub := filepath.Join(dir, "docs", "decisions")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "LOCKED.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func lockedRegistryFixtureOfSize(size int) string {
	base := "decisions: []\n"
	pad := size - len(base)
	return "#" + strings.Repeat("x", pad-2) + "\n" + base
}

// A repository without the file is an empty registry, not an error.
func TestLoadLockedRegistryMissingFile(t *testing.T) {
	reg, err := LoadLockedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if reg == nil || len(reg.Decisions) != 0 {
		t.Fatalf("registry = %+v", reg)
	}
}

func TestLoadLockedRegistryEmptyFile(t *testing.T) {
	dir := writeLockedRegistry(t, "")
	reg, err := LoadLockedRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Decisions) != 0 {
		t.Fatalf("decisions = %+v", reg.Decisions)
	}
}

func TestLoadLockedRegistryCommentOnlyFile(t *testing.T) {
	dir := writeLockedRegistry(t, "# 只有注释\n# decisions 先不填\n")
	reg, err := LoadLockedRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Decisions) != 0 {
		t.Fatalf("decisions = %+v", reg.Decisions)
	}
}

func TestLoadLockedRegistryRejectsMultipleDocuments(t *testing.T) {
	dir := writeLockedRegistry(t, "decisions: []\n---\ndecisions: []\n")
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "多个 YAML 文档") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadLockedRegistryExactly65536Bytes(t *testing.T) {
	content := lockedRegistryFixtureOfSize(65536)
	if len(content) != 65536 {
		t.Fatalf("fixture is %d bytes", len(content))
	}
	dir := writeLockedRegistry(t, content)
	reg, err := LoadLockedRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Decisions) != 0 {
		t.Fatalf("decisions = %+v", reg.Decisions)
	}
}

func TestLoadLockedRegistry65537Bytes(t *testing.T) {
	content := lockedRegistryFixtureOfSize(65537)
	if len(content) != 65537 {
		t.Fatalf("fixture is %d bytes", len(content))
	}
	dir := writeLockedRegistry(t, content)
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("err = %v", err)
	}
}

// A valid file parses whole: the mode defaults to warn, and an unquoted
// yaml date lands in the string field as written.
func TestLoadLockedRegistryParsesValidFile(t *testing.T) {
	dir := writeLockedRegistry(t, `decisions:
  - id: D1
    decision: 嵌入画布左侧导航固定 160px
    paths: ["apps/web/src/**/SideToolbar*"]
    guards: ["apps/web/src/**/SideToolbar.test.ts"]
    pins: [{file: "apps/web/src/embed/layout.ts", contains: "160"}]
    approved: 2026-12-01
    review_by: 2027-03-01
    source: "用户原话"
    mode: block
    retired: false
  - id: D2
    decision: 另一条
    paths: ["x/**"]
    guards: []
`)
	reg, err := LoadLockedRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Decisions) != 2 {
		t.Fatalf("decisions = %+v", reg.Decisions)
	}
	d := reg.Decisions[0]
	if d.ID != "D1" || d.Mode != "block" || len(d.Paths) != 1 || len(d.Pins) != 1 || d.Pins[0].Contains != "160" {
		t.Fatalf("D1 = %+v", d)
	}
	if d.Approved != "2026-12-01" || d.ReviewBy != "2027-03-01" {
		t.Fatalf("dates = %q %q", d.Approved, d.ReviewBy)
	}
	if reg.Decisions[1].Mode != "warn" {
		t.Fatalf("default mode = %q", reg.Decisions[1].Mode)
	}
}

func TestLoadLockedRegistryUnknownField(t *testing.T) {
	dir := writeLockedRegistry(t, "decisions:\n  - id: D1\n    decison: 拼错的字段名\n")
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "解析失败") || !strings.Contains(err.Error(), "decison") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadLockedRegistryBadMode(t *testing.T) {
	dir := writeLockedRegistry(t, "decisions:\n  - id: D1\n    decision: x\n    mode: strict\n")
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "warn 或 block") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadLockedRegistryBlockWithoutGuards(t *testing.T) {
	dir := writeLockedRegistry(t, "decisions:\n  - id: D1\n    decision: x\n    mode: block\n")
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "guards") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadLockedRegistryOver64KB(t *testing.T) {
	pad := strings.Repeat("# 注释\n", 70000/7)
	dir := writeLockedRegistry(t, pad+"decisions: []\n")
	info, err := os.Stat(filepath.Join(dir, "docs", "decisions", "LOCKED.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= 65536 {
		t.Fatalf("fixture is %d bytes, not over the limit", info.Size())
	}
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadLockedRegistryOver100Active(t *testing.T) {
	var b strings.Builder
	b.WriteString("decisions:\n")
	for i := 0; i < 101; i++ {
		fmt.Fprintf(&b, "  - id: D%d\n    decision: x\n", i)
	}
	dir := writeLockedRegistry(t, b.String())
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "100") {
		t.Fatalf("err = %v", err)
	}
}

// Retired entries do not count against the 100-entry limit.
func TestLoadLockedRegistryRetiredNotCounted(t *testing.T) {
	var b strings.Builder
	b.WriteString("decisions:\n")
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&b, "  - id: D%d\n    decision: x\n", i)
	}
	for i := 100; i < 130; i++ {
		fmt.Fprintf(&b, "  - id: D%d\n    decision: x\n    retired: true\n", i)
	}
	dir := writeLockedRegistry(t, b.String())
	if _, err := LoadLockedRegistry(dir); err != nil {
		t.Fatal(err)
	}
}

func TestLoadLockedRegistrySyntaxError(t *testing.T) {
	dir := writeLockedRegistry(t, "decisions:\n  - id: D1\n    decision: [unclosed\n")
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "解析失败") {
		t.Fatalf("err = %v", err)
	}
}

// Over-60-rune decision text is a parse error, and retired entries are
// validated just the same — they only escape the count and the matching.
func TestLoadLockedRegistryDecisionTooLong(t *testing.T) {
	dir := writeLockedRegistry(t, "decisions:\n  - id: D1\n    decision: "+strings.Repeat("字", 61)+"\n")
	if _, err := LoadLockedRegistry(dir); err == nil || !strings.Contains(err.Error(), "60") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadLockedRegistryRetiredStillValidated(t *testing.T) {
	dir := writeLockedRegistry(t, "decisions:\n  - id: D1\n    decision: x\n    mode: strict\n    retired: true\n")
	if _, err := LoadLockedRegistry(dir); err == nil {
		t.Fatal("a retired entry with a bad mode parsed without an error")
	}
}

// The glob edges the ADR pins down, one row each.
func TestMatchGlobBoundaries(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		path    string
		want    bool
	}{
		{"doublestar matches zero levels", "apps/**/side.ts", "apps/side.ts", true},
		{"doublestar matches dot directories", "apps/**/side.ts", "apps/.hidden/deep/side.ts", true},
		{"star does not cross directories", "apps/*/side.ts", "apps/a/b/side.ts", false},
		{"star within one directory", "apps/*/side.ts", "apps/a/side.ts", true},
		{"case insensitive", "APPS/WEB/**", "apps/web/x.ts", true},
		{"leading dot slash stripped", "apps/web/**", "./apps/web/x.ts", true},
		{"question mark is literal and does not match a letter", "apps/?.ts", "apps/a.ts", false},
		{"question mark matches itself", "apps/?.ts", "apps/?.ts", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reg := &LockedRegistry{Decisions: []LockedDecision{{ID: "D1", Decision: "x", Paths: []string{c.pattern}}}}
			got := len(reg.Match([]string{c.path})) == 1
			if got != c.want {
				t.Errorf("match(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
			}
		})
	}
}

func TestNormalizeGlobPath(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"leading slash stripped", "/apps/web/x.ts", "apps/web/x.ts"},
		{"dot dot segments cleaned", "apps/../secret", "secret"},
		{"leading dot slash stripped", "./apps/web/x.ts", "apps/web/x.ts"},
		{"lowercased", "APPS/WEB/X.ts", "apps/web/x.ts"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := normalizeGlobPath(c.in); got != c.want {
				t.Errorf("normalizeGlobPath(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestMatchGlobAdjacentDoubleStars(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"apps/side.ts", true},
		{"apps/a/b/side.ts", true},
		{"apps/other.ts", false},
	}
	for _, c := range cases {
		if got := matchGlob("apps/**/**/side.ts", c.path); got != c.want {
			t.Errorf("matchGlob adjacent doublestars with %q = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestMatchGlobDoubleStarStress(t *testing.T) {
	run := func(t *testing.T, pattern, path string) {
		t.Helper()
		start := time.Now()
		got := matchGlob(pattern, path)
		elapsed := time.Since(start)
		if got {
			t.Fatal("a non-matching path matched")
		}
		if elapsed >= time.Second {
			t.Fatalf("match took %v, over one second", elapsed)
		}
	}

	t.Run("alternating doublestar literal pairs", func(t *testing.T) {
		patternParts := make([]string, 0, 51)
		for i := 0; i < 25; i++ {
			patternParts = append(patternParts, "**", "a")
		}
		patternParts = append(patternParts, "z")
		pathParts := make([]string, 0, 41)
		for i := 0; i < 40; i++ {
			pathParts = append(pathParts, "a")
		}
		pathParts = append(pathParts, "b")
		run(t, strings.Join(patternParts, "/"), strings.Join(pathParts, "/"))
	})

	t.Run("consecutive doublestars", func(t *testing.T) {
		patternParts := make([]string, 0, 31)
		for i := 0; i < 30; i++ {
			patternParts = append(patternParts, "**")
		}
		patternParts = append(patternParts, "x")
		pathParts := make([]string, 0, 30)
		for i := 0; i < 30; i++ {
			pathParts = append(pathParts, "a")
		}
		run(t, strings.Join(patternParts, "/"), strings.Join(pathParts, "/"))
	})
}

func TestMatchEmptyAndDotDotPatterns(t *testing.T) {
	t.Run("empty pattern matches no path", func(t *testing.T) {
		reg := &LockedRegistry{Decisions: []LockedDecision{{ID: "D1", Decision: "x", Paths: []string{"", "./"}}}}
		for _, path := range []string{"", ".", "apps/web/x.ts"} {
			if got := reg.Match([]string{path}); len(got) != 0 {
				t.Fatalf("matches for %q = %+v", path, got)
			}
		}
	})

	t.Run("dot dot pattern only matches the literal dot dot path", func(t *testing.T) {
		reg := &LockedRegistry{Decisions: []LockedDecision{{ID: "D1", Decision: "x", Paths: []string{"../x"}}}}
		if got := reg.Match([]string{"../x"}); len(got) != 1 {
			t.Fatalf("literal ../x matches = %+v", got)
		}
		for _, path := range []string{"x", "foo/x", "foo/../x", "../y"} {
			if got := reg.Match([]string{path}); len(got) != 0 {
				t.Fatalf("matches for %q = %+v", path, got)
			}
		}
	})
}

// A retired entry never matches, however well its paths fit.
func TestMatchRetiredDoesNotMatch(t *testing.T) {
	reg := &LockedRegistry{Decisions: []LockedDecision{
		{ID: "D1", Decision: "x", Paths: []string{"apps/**"}, Retired: true},
		{ID: "D2", Decision: "x", Paths: []string{"apps/**"}},
	}}
	got := reg.Match([]string{"apps/web/x.ts"})
	if len(got) != 1 || got[0].ID != "D2" {
		t.Fatalf("matches = %+v", got)
	}
}

func TestMatchNothingMatches(t *testing.T) {
	reg := &LockedRegistry{Decisions: []LockedDecision{{ID: "D1", Decision: "x", Paths: []string{"apps/**"}}}}
	if got := reg.Match([]string{"cmd/main.go"}); len(got) != 0 {
		t.Fatalf("matches = %+v", got)
	}
}

// The snapshot round-trips clean, and one byte changed in the registry is
// tampered=true.
func TestVerifyLockedSnapshotDetectsOneByteChange(t *testing.T) {
	content := "decisions:\n  - id: D1\n    decision: x\n"
	dir := writeLockedRegistry(t, content)
	reg, err := LoadLockedRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := t.TempDir()
	if err := SnapshotLockedRegistry(cfg, "repo-one", reg); err != nil {
		t.Fatal(err)
	}
	tampered, err := VerifyLockedSnapshot(cfg, "repo-one", reg)
	if err != nil || tampered {
		t.Fatalf("clean verify = %v %v", tampered, err)
	}
	changed := strings.Replace(content, "decision: x", "decision: y", 1)
	registryPath := filepath.Join(dir, "docs", "decisions", "LOCKED.yaml")
	if err := os.WriteFile(registryPath, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadLockedRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	tampered, err = VerifyLockedSnapshot(cfg, "repo-one", reloaded)
	if err != nil || !tampered {
		t.Fatalf("after one byte changed on disk = %v %v", tampered, err)
	}
}

func TestVerifyLockedSnapshotDetectsDeletedRegistry(t *testing.T) {
	dir := writeLockedRegistry(t, "decisions:\n  - id: D1\n    decision: x\n")
	reg, err := LoadLockedRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := t.TempDir()
	if err := SnapshotLockedRegistry(cfg, "repo-one", reg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "docs", "decisions", "LOCKED.yaml")); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadLockedRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Decisions) != 0 {
		t.Fatalf("decisions = %+v", reloaded.Decisions)
	}
	tampered, err := VerifyLockedSnapshot(cfg, "repo-one", reloaded)
	if err != nil || !tampered {
		t.Fatalf("after registry deletion = %v %v", tampered, err)
	}
}

func TestLockedSnapshotFilePermissions0600(t *testing.T) {
	reg := &LockedRegistry{raw: []byte("decisions: []\n")}
	cfg := t.TempDir()
	if err := SnapshotLockedRegistry(cfg, "repo-one", reg); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(lockedSnapshotPath(cfg, "repo-one"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestSnapshotLockedRegistryRestoresPermissions0600(t *testing.T) {
	reg := &LockedRegistry{raw: []byte("decisions: []\n")}
	cfg := t.TempDir()
	if err := SnapshotLockedRegistry(cfg, "repo-one", reg); err != nil {
		t.Fatal(err)
	}
	path := lockedSnapshotPath(cfg, "repo-one")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SnapshotLockedRegistry(cfg, "repo-one", reg); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("permissions after rewrite = %o, want 600", info.Mode().Perm())
	}
}

// A missing snapshot is an error, not a silent pass.
func TestVerifyLockedSnapshotMissing(t *testing.T) {
	reg := &LockedRegistry{raw: []byte("x")}
	if _, err := VerifyLockedSnapshot(t.TempDir(), "repo-one", reg); err == nil {
		t.Fatal("a missing snapshot verified without an error")
	}
}

// Two keys that sanitize to the same text still get different snapshot files.
func TestSafeRepoKeyKeepsKeysApart(t *testing.T) {
	keyA := safeRepoKey("/a/b")
	keyB := safeRepoKey("-a-b")
	if keyA == keyB || keyA == "" {
		t.Fatalf("keys collide: %q %q", keyA, keyB)
	}
	if strings.ContainsRune(keyA, '/') {
		t.Fatalf("unsafe file name %q", keyA)
	}
}

func TestSafeRepoKeyTruncatesLongKeys(t *testing.T) {
	key := strings.Repeat("a", 300)
	got := safeRepoKey(key)
	if len(got) != 64+1+16 {
		t.Fatalf("safe key length = %d, want %d: %q", len(got), 64+1+16, got)
	}
	if !strings.HasPrefix(got, strings.Repeat("a", 64)+"-") {
		t.Fatalf("safe key prefix = %q", got)
	}
	if len(got+".sha256") > 255 {
		t.Fatalf("file name is %d bytes, over 255", len(got+".sha256"))
	}
}
