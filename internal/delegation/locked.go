package delegation

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// The locked-decisions registry (ADR 0018 §1): each repository may carry
// docs/decisions/LOCKED.yaml listing the decisions its user has settled.
// This file only reads and parses that registry and keeps an integrity
// snapshot of it; nothing here is wired into rounds, merges or the policy
// yet. Everything fails closed: a registry that does not parse is an error,
// never a silent pass.

const (
	// lockedRegistryMaxBytes bounds the registry file; a bigger one is
	// almost certainly not a hand-kept list.
	lockedRegistryMaxBytes = 65536
	// lockedRegistryMaxActive bounds the entries not retired.
	lockedRegistryMaxActive = 100
	// lockedDecisionMaxRunes bounds the one-line decision text.
	lockedDecisionMaxRunes = 60
)

// LockedPin pins a literal string to a file: the decision holds while the
// file still contains it.
type LockedPin struct {
	File     string `yaml:"file"`
	Contains string `yaml:"contains"`
}

// LockedDecision is one entry of the registry. Mode is "warn" or "block"
// (empty means "warn"); a retired entry is kept in the file for the record
// but neither counts against the entry limit nor matches anything.
type LockedDecision struct {
	ID       string      `yaml:"id"`
	Decision string      `yaml:"decision"`
	Paths    []string    `yaml:"paths"`
	Guards   []string    `yaml:"guards"`
	Pins     []LockedPin `yaml:"pins"`
	Approved string      `yaml:"approved"`
	ReviewBy string      `yaml:"review_by"`
	Source   string      `yaml:"source"`
	Mode     string      `yaml:"mode"`
	Retired  bool        `yaml:"retired"`
}

// LockedRegistry is what docs/decisions/LOCKED.yaml parsed into. raw holds
// the file's original bytes so the integrity snapshot hashes exactly what
// was on disk.
type LockedRegistry struct {
	Decisions []LockedDecision
	raw       []byte
}

// LoadLockedRegistry reads the working-tree registry of the repository at
// repoRoot — never git, never HEAD, so a decision registered but not yet
// committed is still seen. No file is an empty registry, not an error.
// Anything else wrong with the file is an error: unknown fields, a mode
// outside warn|block, a block entry without guards, a decision text over
// 60 runes, a file over 64KB or over 100 entries not retired.
func LoadLockedRegistry(repoRoot string) (*LockedRegistry, error) {
	path := filepath.Join(repoRoot, "docs", "decisions", "LOCKED.yaml")
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &LockedRegistry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("定案登记表读不了：%w", err)
	}
	if len(raw) > lockedRegistryMaxBytes {
		return nil, fmt.Errorf("定案登记表 %d 字节，超过 %d 字节上限", len(raw), lockedRegistryMaxBytes)
	}
	var doc struct {
		Decisions []LockedDecision `yaml:"decisions"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return &LockedRegistry{raw: raw}, nil
		}
		return nil, fmt.Errorf("定案登记表解析失败：%w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("定案登记表解析失败：包含多个 YAML 文档")
	}
	active := 0
	for i := range doc.Decisions {
		d := &doc.Decisions[i]
		where := d.ID
		if where == "" {
			where = fmt.Sprintf("第 %d 条", i+1)
		}
		if d.Mode == "" {
			d.Mode = "warn"
		}
		if d.Mode != "warn" && d.Mode != "block" {
			return nil, fmt.Errorf("定案 %s：mode「%s」只能是 warn 或 block", where, d.Mode)
		}
		if d.Mode == "block" && len(d.Guards) == 0 {
			return nil, fmt.Errorf("定案 %s：mode 是 block 但 guards 是空的", where)
		}
		if utf8.RuneCountInString(d.Decision) > lockedDecisionMaxRunes {
			return nil, fmt.Errorf("定案 %s：decision 超过 %d 字", where, lockedDecisionMaxRunes)
		}
		if !d.Retired {
			active++
		}
	}
	if active > lockedRegistryMaxActive {
		return nil, fmt.Errorf("定案登记表有 %d 条有效条目，超过 %d 条上限", active, lockedRegistryMaxActive)
	}
	return &LockedRegistry{Decisions: doc.Decisions, raw: raw}, nil
}

// Match returns the entries whose paths globs match any of the given paths.
// Both sides are lowercased and cleaned as slash-separated relative paths
// first; "**" matches zero or more directory levels (dot directories
// included), "*" does not cross a directory, and negation is not supported.
// Retired entries never match.
func (r *LockedRegistry) Match(paths []string) []LockedDecision {
	var out []LockedDecision
	for _, d := range r.Decisions {
		if d.Retired {
			continue
		}
		if matchesAny(d.Paths, paths) {
			out = append(out, d)
		}
	}
	return out
}

// Covers tells whether any active entry governs path through either its
// paths or its guards. It reuses exactly the registry's glob semantics;
// retired entries cover nothing.
func (r *LockedRegistry) Covers(path string) bool {
	if r == nil {
		return false
	}
	for _, d := range r.Decisions {
		if d.Retired {
			continue
		}
		if matchesAny(d.Paths, []string{path}) || matchesAny(d.Guards, []string{path}) {
			return true
		}
	}
	return false
}

func matchesAny(patterns, paths []string) bool {
	for _, pattern := range patterns {
		pat := normalizeGlobPath(pattern)
		if pat == "." {
			continue
		}
		for _, p := range paths {
			if matchGlob(pat, normalizeGlobPath(p)) {
				return true
			}
		}
	}
	return false
}

func normalizeGlobPath(p string) string {
	p = filepath.ToSlash(p)
	p = strings.ToLower(p)
	p = strings.TrimLeft(p, "/")
	return pathpkg.Clean(p)
}

// matchGlob matches a slash-split glob against a slash-split path, both
// already normalized.
func matchGlob(pattern, path string) bool {
	return matchGlobSegments(strings.Split(pattern, "/"), strings.Split(path, "/"))
}

func matchGlobSegments(pat, str []string) bool {
	collapsed := make([]string, 0, len(pat))
	for _, seg := range pat {
		if seg == "**" && len(collapsed) > 0 && collapsed[len(collapsed)-1] == "**" {
			continue
		}
		collapsed = append(collapsed, seg)
	}
	pat = collapsed

	type state struct {
		patIndex int
		strIndex int
	}
	memo := make(map[state]bool)
	var match func(patIndex, strIndex int) bool
	match = func(patIndex, strIndex int) bool {
		key := state{patIndex: patIndex, strIndex: strIndex}
		if result, ok := memo[key]; ok {
			return result
		}
		result := false
		switch {
		case patIndex == len(pat):
			result = strIndex == len(str)
		case pat[patIndex] == "**":
			if patIndex == len(pat)-1 {
				result = true
			} else {
				for i := strIndex; i <= len(str); i++ {
					if match(patIndex+1, i) {
						result = true
						break
					}
				}
			}
		case strIndex < len(str) && matchGlobSegment(pat[patIndex], str[strIndex]):
			result = match(patIndex+1, strIndex+1)
		}
		memo[key] = result
		return result
	}
	return match(0, 0)
}

// matchGlobSegment is wildcard matching inside one path segment: "*" never
// crosses a directory because the segment has no slash in it.
func matchGlobSegment(pattern, s string) bool {
	pat := []rune(pattern)
	str := []rune(s)
	px, sx := 0, 0
	star, back := -1, 0
	for sx < len(str) {
		switch {
		case px < len(pat) && pat[px] == str[sx]:
			px++
			sx++
		case px < len(pat) && pat[px] == '*':
			star = px
			back = sx
			px++
		case star != -1:
			px = star + 1
			back++
			sx = back
		default:
			return false
		}
	}
	for px < len(pat) && pat[px] == '*' {
		px++
	}
	return px == len(pat)
}

// The integrity snapshot (ADR 0018 §1): the SHA-256 of the registry's bytes
// as they were read, kept under configDir with 0600 so an engine editing the
// source checkout's registry directly shows up as tampered at the end of the
// round. repoKey names the repository; it is made filesystem-safe before it
// becomes a file name.
func lockedSnapshotPath(configDir, repoKey string) string {
	return filepath.Join(configDir, "locked-registry-snapshots", safeRepoKey(repoKey)+".sha256")
}

// safeRepoKey keeps letters, digits, dot, dash and underscore, replaces
// everything else with a dash, and adds a short hash of the original so two
// keys that sanitize to the same text still get different files.
func safeRepoKey(key string) string {
	var b strings.Builder
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	cleaned := b.String()
	if len(cleaned) > 64 {
		cleaned = cleaned[:64]
	}
	sum := sha256.Sum256([]byte(key))
	return cleaned + "-" + hex.EncodeToString(sum[:8])
}

// SnapshotLockedRegistry records the SHA-256 of the registry's bytes.
func SnapshotLockedRegistry(configDir, repoKey string, reg *LockedRegistry) error {
	sum := sha256.Sum256(reg.raw)
	content := hex.EncodeToString(sum[:]) + "\n"
	path := lockedSnapshotPath(configDir, repoKey)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(content)); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// VerifyLockedSnapshot compares the registry's current bytes against the
// recorded snapshot. tampered is true when the two differ; a missing
// snapshot is an error, because it means either SnapshotLockedRegistry never
// ran or the snapshot itself was removed.
func VerifyLockedSnapshot(configDir, repoKey string, reg *LockedRegistry) (tampered bool, err error) {
	data, err := os.ReadFile(lockedSnapshotPath(configDir, repoKey))
	if errors.Is(err, fs.ErrNotExist) {
		return false, errors.New("定案登记表的完整性快照不存在")
	}
	if err != nil {
		return false, fmt.Errorf("定案登记表快照读不了：%w", err)
	}
	sum := sha256.Sum256(reg.raw)
	return strings.TrimSpace(string(data)) != hex.EncodeToString(sum[:]), nil
}
