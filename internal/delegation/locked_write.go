package delegation

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// This file is the writing half of ADR 0018's registry commands. Reading
// stays in locked.go; the functions here change docs/decisions/LOCKED.yaml
// through yaml.v3 nodes so comments people wrote survive the rewrite. The
// cross-process lock deliberately lives in the bridge's private directory:
// updateLockedFile would put a persistent .lock beside the registry, and a
// decision command must leave no trace in the source repository but the
// registry itself.

type lockedDecisionAddInput struct {
	Decision string
	Paths    []string
	Guards   []string
	Pins     []LockedPin
	Mode     string
	ReviewBy string
	Source   string
}

type lockedWriteResult struct {
	ID           string
	Registry     string
	BeforeSHA256 string
	AfterSHA256  string
}

func sha256HexOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func splitCommaList(text, flag string) ([]string, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var out []string
	for _, piece := range strings.Split(text, ",") {
		piece = strings.TrimSpace(piece)
		if piece == "" {
			return nil, fmt.Errorf("%s 里有空项", flag)
		}
		out = append(out, piece)
	}
	return out, nil
}

func parseLockedPins(text string) ([]LockedPin, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var out []LockedPin
	for _, piece := range strings.Split(text, ",") {
		piece = strings.TrimSpace(piece)
		file, contains, ok := strings.Cut(piece, ":")
		if !ok || strings.TrimSpace(file) == "" || contains == "" {
			return nil, fmt.Errorf("--pins 的每一项要写成 file:contains：%q", piece)
		}
		out = append(out, LockedPin{File: strings.TrimSpace(file), Contains: contains})
	}
	return out, nil
}

func validDecisionDate(text string) bool {
	if len(text) != len("2006-01-02") {
		return false
	}
	_, err := time.Parse("2006-01-02", text)
	return err == nil
}

func validateLockedDecisionAdd(input lockedDecisionAddInput) error {
	if strings.TrimSpace(input.Decision) == "" {
		return errors.New("--decision 是必填的：定案的一句话")
	}
	if utf8.RuneCountInString(input.Decision) > lockedDecisionMaxRunes {
		return fmt.Errorf("--decision 超过 %d 字", lockedDecisionMaxRunes)
	}
	if len(input.Paths) == 0 {
		return errors.New("--paths 是必填的：管辖路径 glob，逗号分隔")
	}
	if len(input.Guards) == 0 {
		return errors.New("--guards 是必填的：守门测试路径 glob，逗号分隔")
	}
	if input.Mode == "" {
		input.Mode = "warn"
	}
	if input.Mode != "warn" && input.Mode != "block" {
		return fmt.Errorf("--mode 只能是 warn 或 block：%q", input.Mode)
	}
	if input.ReviewBy != "" && !validDecisionDate(input.ReviewBy) {
		return fmt.Errorf("--review-by 要是 YYYY-MM-DD：%q", input.ReviewBy)
	}
	return nil
}

func looksLikeCommitHash(text string) bool {
	text = strings.TrimSpace(text)
	if len(text) < 7 || len(text) > 40 {
		return false
	}
	for _, c := range []byte(text) {
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' {
			continue
		}
		return false
	}
	return true
}

// parseLockedRegistryBytes applies the same fail-closed rules as
// LoadLockedRegistry to bytes that are about to be rewritten. Duplicating the
// small validation here keeps the reader's file-based API untouched.
func parseLockedRegistryBytes(raw []byte) (*LockedRegistry, error) {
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

func yamlString(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func yamlBool(value bool) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(value)}
}

func yamlStringSequence(values []string) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, value := range values {
		seq.Content = append(seq.Content, yamlString(value))
	}
	return seq
}

func yamlPinsSequence(pins []LockedPin) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, pin := range pins {
		item := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		item.Content = append(item.Content,
			yamlString("file"), yamlString(pin.File),
			yamlString("contains"), yamlString(pin.Contains),
		)
		seq.Content = append(seq.Content, item)
	}
	return seq
}

func yamlMappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func ensureYamlMappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if value := yamlMappingValue(mapping, key); value != nil {
		return value
	}
	value := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: ""}
	mapping.Content = append(mapping.Content, yamlString(key), value)
	return value
}

func newLockedYamlDocument() *yaml.Node {
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	return &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
}

func lockedYamlDocument(raw []byte) (*yaml.Node, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return newLockedYamlDocument(), nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("定案登记表解析失败：%w", err)
	}
	if doc.Kind == 0 {
		return newLockedYamlDocument(), nil
	}
	if doc.Kind != yaml.DocumentNode {
		return nil, errors.New("定案登记表解析失败：不是一个 YAML 文档")
	}
	if len(doc.Content) == 0 {
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		replacement := &yaml.Node{
			Kind:        yaml.MappingNode,
			Tag:         "!!map",
			HeadComment: root.HeadComment,
			LineComment: root.LineComment,
			FootComment: root.FootComment,
		}
		doc.Content[0] = replacement
		root = replacement
	}
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("定案登记表解析失败：顶层不是映射")
	}
	return &doc, nil
}

func lockedDecisionsSequence(doc *yaml.Node) (*yaml.Node, error) {
	root := doc.Content[0]
	value := ensureYamlMappingValue(root, "decisions")
	if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
		value.Kind = yaml.SequenceNode
		value.Tag = "!!seq"
		value.Value = ""
		value.Content = nil
		return value, nil
	}
	if value.Kind != yaml.SequenceNode {
		return nil, errors.New("定案登记表解析失败：decisions 不是列表")
	}
	return value, nil
}

func encodeLockedYamlDocument(doc *yaml.Node) ([]byte, error) {
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func nextLockedDecisionID(decisions []LockedDecision) string {
	max := 0
	for _, d := range decisions {
		if len(d.ID) < 2 || d.ID[0] != 'D' {
			continue
		}
		n, err := strconv.Atoi(d.ID[1:])
		if err == nil && n > max {
			max = n
		}
	}
	return "D" + strconv.Itoa(max+1)
}

func lockedDecisionNode(input lockedDecisionAddInput, id string, now time.Time) *yaml.Node {
	mode := input.Mode
	if mode == "" {
		mode = "warn"
	}
	entry := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	entry.Content = append(entry.Content,
		yamlString("id"), yamlString(id),
		yamlString("decision"), yamlString(input.Decision),
		yamlString("paths"), yamlStringSequence(input.Paths),
		yamlString("guards"), yamlStringSequence(input.Guards),
		yamlString("pins"), yamlPinsSequence(input.Pins),
		yamlString("approved"), yamlString(now.Format("2006-01-02")),
		yamlString("review_by"), yamlString(input.ReviewBy),
		yamlString("source"), yamlString(input.Source),
		yamlString("mode"), yamlString(mode),
		yamlString("retired"), yamlBool(false),
	)
	return entry
}

const lockedRegistryNewFileHeader = "# 定案登记表（ADR 0018）\n# 由 open-agents-bridge delegate decision 维护；也可以手工编辑，字段写错会被拒绝。\n"

func leadingWhitespace(line string) string {
	for i, r := range line {
		if r != ' ' && r != '\t' {
			return line[:i]
		}
	}
	return line
}

// decisionsBlockAtEOF finds the one top-level key the schema allows when it
// is a block list. Because KnownFields permits no sibling key, everything
// after it (apart from trailing comments) belongs to that list.
func decisionsBlockAtEOF(raw []byte) (indent string, at int, ok bool) {
	lines := strings.SplitAfter(string(raw), "\n")
	decisionsIndent := ""
	decisionsLine := -1
	for i, line := range lines {
		trimmedLine := strings.TrimRight(line, "\r\n")
		space := leadingWhitespace(trimmedLine)
		rest := strings.TrimPrefix(trimmedLine, space)
		if !strings.HasPrefix(rest, "decisions:") {
			continue
		}
		after := strings.TrimSpace(strings.TrimPrefix(rest, "decisions:"))
		if after != "" && !strings.HasPrefix(after, "#") {
			return "", 0, false
		}
		decisionsIndent, decisionsLine = space, i
		break
	}
	if decisionsLine < 0 {
		return "", 0, false
	}
	indent = decisionsIndent + "  "
	offset := 0
	for i, line := range lines {
		if i <= decisionsLine {
			offset += len(line)
			continue
		}
		trimmedLine := strings.TrimRight(line, "\r\n")
		space := leadingWhitespace(trimmedLine)
		if strings.HasPrefix(strings.TrimPrefix(trimmedLine, space), "-") && len(space) >= len(decisionsIndent) {
			indent = space
			break
		}
		offset += len(line)
	}

	// Insert before a trailing run of blank lines and comments, so a file-foot
	// comment remains at the foot. Everything before the insertion point is
	// byte-for-byte the file as a person wrote it.
	lines = strings.SplitAfter(string(raw), "\n")
	offsets := make([]int, len(lines)+1)
	for i, line := range lines {
		offsets[i+1] = offsets[i] + len(line)
	}
	insertLine := len(lines)
	for insertLine > 0 {
		trimmed := strings.TrimSpace(lines[insertLine-1])
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			break
		}
		insertLine--
	}
	at = offsets[insertLine]
	return indent, at, true
}

func lockedEntryFragment(entry *yaml.Node, indent string) ([]byte, error) {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{entry}}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{seq}}
	encoded, err := encodeLockedYamlDocument(doc)
	if err != nil {
		return nil, err
	}
	lines := strings.SplitAfter(string(encoded), "\n")
	var out strings.Builder
	for _, line := range lines {
		if strings.TrimRight(line, "\r\n") == "" {
			out.WriteString(line)
		} else {
			out.WriteString(indent)
			out.WriteString(line)
		}
	}
	return []byte(out.String()), nil
}

// appendLockedEntryPreservingLayout appends the encoded node without touching
// any byte of the existing registry. It returns ok=false for the few shapes
// (decisions: [], a missing decisions key) where no safe textual insertion
// point exists; those rare shapes fall back to a whole-document Node encode.
func appendLockedEntryPreservingLayout(raw []byte, entry *yaml.Node) ([]byte, bool, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false, nil
	}
	indent, at, ok := decisionsBlockAtEOF(raw)
	if !ok {
		return nil, false, nil
	}
	fragment, err := lockedEntryFragment(entry, indent)
	if err != nil {
		return nil, false, err
	}
	var out bytes.Buffer
	out.Write(raw[:at])
	if at > 0 && raw[at-1] != '\n' {
		out.WriteByte('\n')
	}
	out.Write(fragment)
	out.Write(raw[at:])
	candidate := out.Bytes()
	if _, err := parseLockedRegistryBytes(candidate); err != nil {
		return nil, false, nil
	}
	return candidate, true, nil
}

func mutateLockedRegistryAdd(raw []byte, input lockedDecisionAddInput, now time.Time, assigned *string) ([]byte, error) {
	if err := validateLockedDecisionAdd(input); err != nil {
		return nil, err
	}
	parsed, err := parseLockedRegistryBytes(raw)
	if err != nil {
		return nil, err
	}
	id := nextLockedDecisionID(parsed.Decisions)
	input.Decision = strings.TrimSpace(input.Decision)
	doc, err := lockedYamlDocument(raw)
	if err != nil {
		return nil, err
	}
	seq, err := lockedDecisionsSequence(doc)
	if err != nil {
		return nil, err
	}
	entry := lockedDecisionNode(input, id, now)
	seq.Content = append(seq.Content, entry)
	encoded, err := encodeLockedYamlDocument(doc)
	if err != nil {
		return nil, err
	}
	if preserved, ok, err := appendLockedEntryPreservingLayout(raw, entry); err != nil {
		return nil, err
	} else if ok {
		encoded = preserved
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		encoded = append([]byte(lockedRegistryNewFileHeader), encoded...)
	}
	if _, err := parseLockedRegistryBytes(encoded); err != nil {
		return nil, err
	}
	*assigned = id
	return encoded, nil
}

// replaceYamlScalarAtNode replaces exactly the scalar token node points at.
// yaml.v3's encoder normalizes a whole document; retirement must instead be
// the one-token change it semantically is, leaving handwritten layout alone.
func replaceYamlScalarAtNode(raw []byte, node *yaml.Node, replacement string) ([]byte, error) {
	if node == nil || node.Line < 1 || node.Column < 1 || node.Value == "" {
		return nil, errors.New("YAML 节点没有可替换的位置")
	}
	lines := bytes.SplitAfter(raw, []byte("\n"))
	if node.Line > len(lines) {
		return nil, errors.New("YAML 节点位置超出文件")
	}
	line := lines[node.Line-1]
	start := node.Column - 1
	if start < 0 || start > len(line) {
		return nil, errors.New("YAML 节点列位置超出文件")
	}
	if start+len(node.Value) > len(line) || string(line[start:start+len(node.Value)]) != node.Value {
		at := bytes.Index(line[start:], []byte(node.Value))
		if at < 0 {
			return nil, errors.New("YAML 节点位置没有对应的原值")
		}
		start += at
	}
	var out bytes.Buffer
	for i, part := range lines {
		if i+1 != node.Line {
			out.Write(part)
			continue
		}
		out.Write(part[:start])
		out.WriteString(replacement)
		out.Write(part[start+len(node.Value):])
	}
	return out.Bytes(), nil
}

func mutateLockedRegistryRetire(raw []byte, id string) ([]byte, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("--decision 是必填的：要 retire 的定案编号")
	}
	parsed, err := parseLockedRegistryBytes(raw)
	if err != nil {
		return nil, err
	}
	found := false
	for _, d := range parsed.Decisions {
		if d.ID == id {
			found = true
			if d.Retired {
				return nil, fmt.Errorf("定案 %s 已经 retired", id)
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("登记表里没有定案 %s", id)
	}
	doc, err := lockedYamlDocument(raw)
	if err != nil {
		return nil, err
	}
	seq, err := lockedDecisionsSequence(doc)
	if err != nil {
		return nil, err
	}
	changed := false
	for _, entry := range seq.Content {
		if entry.Kind != yaml.MappingNode {
			continue
		}
		idNode := yamlMappingValue(entry, "id")
		if idNode == nil || idNode.Value != id {
			continue
		}
		if existing := yamlMappingValue(entry, "retired"); existing != nil && existing.Kind == yaml.ScalarNode {
			if surgical, err := replaceYamlScalarAtNode(raw, existing, "true"); err == nil {
				parsedAfter, err := parseLockedRegistryBytes(surgical)
				if err != nil {
					return nil, err
				}
				for _, decision := range parsedAfter.Decisions {
					if decision.ID == id && decision.Retired {
						return surgical, nil
					}
				}
				return nil, fmt.Errorf("retire 后定案 %s 仍不是 retired", id)
			}
		}
		retired := ensureYamlMappingValue(entry, "retired")
		retired.Kind = yaml.ScalarNode
		retired.Tag = "!!bool"
		retired.Value = "true"
		retired.Content = nil
		changed = true
		break
	}
	if !changed {
		return nil, fmt.Errorf("登记表里没有定案 %s", id)
	}
	encoded, err := encodeLockedYamlDocument(doc)
	if err != nil {
		return nil, err
	}
	if _, err := parseLockedRegistryBytes(encoded); err != nil {
		return nil, err
	}
	return encoded, nil
}

func lockedRegistryWriteLockPath(configDir, registry string) string {
	sum := sha256.Sum256([]byte(registry))
	return filepath.Join(configDir, "locked-registry-write-locks", hex.EncodeToString(sum[:])+".lock")
}

// rewriteLockedRegistry serializes the read-modify-write of one registry. The
// lock file is private to the bridge; writeFileAtomic still puts the new
// registry in place whole in the source checkout. committed runs before the
// lock is released, so the audit log's order is the order of the registry
// writes even when two decision commands race.
func rewriteLockedRegistry(configDir, registry string, update func(current []byte) ([]byte, error), committed func(before, after []byte) error) (before, after []byte, err error) {
	if configDir == "" {
		return nil, nil, errors.New("bridge 配置目录未知，不能给定案登记表加写锁")
	}
	lock := lockedRegistryWriteLockPath(configDir, registry)
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		return nil, nil, err
	}
	unlock, err := lockPath(lock)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	before, err = os.ReadFile(registry)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	if errors.Is(err, fs.ErrNotExist) {
		before = nil
	}
	after, err = update(before)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(registry), 0o755); err != nil {
		return nil, nil, err
	}
	if err := writeFileAtomic(registry, after); err != nil {
		return nil, nil, err
	}
	if committed != nil {
		if err := committed(before, after); err != nil {
			return nil, nil, err
		}
	}
	return before, after, nil
}

type lockedCommandAudit struct {
	At           time.Time `json:"at"`
	Command      string    `json:"command"`
	DelegationID string    `json:"delegationId"`
	RepoKey      string    `json:"repoKey"`
	Rel          string    `json:"rel"`
	SourceRepo   string    `json:"sourceRepo"`
	Registry     string    `json:"registry"`
	DecisionID   string    `json:"decisionId"`
	BeforeSHA256 string    `json:"beforeSha256"`
	AfterSHA256  string    `json:"afterSha256"`
	UserSaid     string    `json:"userSaid,omitempty"`
}

func lockedCommandAuditPath(configDir string) string {
	return filepath.Join(configDir, "locked-registry-command-audit.jsonl")
}

func appendLockedCommandAudit(configDir string, audit lockedCommandAudit) error {
	line, err := json.Marshal(audit)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	return updateLockedFile(lockedCommandAuditPath(configDir), func(current []byte) ([]byte, error) {
		return append(current, line...), nil
	})
}

func lockedCommandAudits(configDir string) ([]lockedCommandAudit, error) {
	raw, err := os.ReadFile(lockedCommandAuditPath(configDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []lockedCommandAudit
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var audit lockedCommandAudit
		if err := json.Unmarshal([]byte(line), &audit); err != nil {
			return nil, fmt.Errorf("定案命令审计记录读不懂：%w", err)
		}
		out = append(out, audit)
	}
	return out, nil
}

func recordLockedCommandWrite(configDir, command, delegationID string, repo lockedRepoState, decisionID, userSaid string, before, after []byte, at time.Time) error {
	audit := lockedCommandAudit{
		At: at.UTC(), Command: command, DelegationID: delegationID,
		RepoKey: repo.repoKey, Rel: repo.rel, SourceRepo: repo.source,
		Registry: lockedRegistryPath(repo.source), DecisionID: decisionID,
		BeforeSHA256: sha256HexOf(before), AfterSHA256: sha256HexOf(after),
		UserSaid: userSaid,
	}
	if err := appendLockedCommandAudit(configDir, audit); err != nil {
		return err
	}
	return SnapshotLockedRegistry(configDir, lockedSnapshotKey(delegationID, repo.repoKey), &LockedRegistry{raw: after})
}

func writeLockedDecisionAdd(configDir, delegationID string, repo lockedRepoState, input lockedDecisionAddInput, now time.Time) (lockedWriteResult, error) {
	var id string
	committing := false
	registry := lockedRegistryPath(repo.source)
	before, after, err := rewriteLockedRegistry(configDir, registry, func(current []byte) ([]byte, error) {
		return mutateLockedRegistryAdd(current, input, now, &id)
	}, func(before, after []byte) error {
		committing = true
		return recordLockedCommandWrite(configDir, CmdDecisionAdd, delegationID, repo, id, "", before, after, now)
	})
	if err != nil {
		if committing {
			return lockedWriteResult{}, fmt.Errorf("登记表已写入，但完整性记录写不下来：%w", err)
		}
		return lockedWriteResult{}, err
	}
	return lockedWriteResult{ID: id, Registry: registry, BeforeSHA256: sha256HexOf(before), AfterSHA256: sha256HexOf(after)}, nil
}

func writeLockedDecisionRetire(configDir, delegationID string, repo lockedRepoState, id, userSaid string, now time.Time) (lockedWriteResult, error) {
	committing := false
	registry := lockedRegistryPath(repo.source)
	before, after, err := rewriteLockedRegistry(configDir, registry, func(current []byte) ([]byte, error) {
		return mutateLockedRegistryRetire(current, id)
	}, func(before, after []byte) error {
		committing = true
		return recordLockedCommandWrite(configDir, CmdDecisionRetire, delegationID, repo, id, userSaid, before, after, now)
	})
	if err != nil {
		if committing {
			return lockedWriteResult{}, fmt.Errorf("登记表已写入，但完整性记录写不下来：%w", err)
		}
		return lockedWriteResult{}, err
	}
	return lockedWriteResult{ID: id, Registry: registry, BeforeSHA256: sha256HexOf(before), AfterSHA256: sha256HexOf(after)}, nil
}

// lockedAuditChainCovers answers whether end can be reached from start by the
// audited decision commands of one repository, in the order the commands were
// written. Because the registry writes were serialized by their lock, a chain
// that does not begin exactly at the round-start bytes is not evidence.
func lockedAuditChainCovers(configDir, repoKey string, start, end []byte) bool {
	audits, err := lockedCommandAudits(configDir)
	if err != nil {
		return false
	}
	current := sha256HexOf(start)
	for _, audit := range audits {
		if audit.Command != CmdDecisionAdd && audit.Command != CmdDecisionRetire {
			continue
		}
		if audit.RepoKey != repoKey || audit.BeforeSHA256 != current {
			continue
		}
		current = audit.AfterSHA256
	}
	return current == sha256HexOf(end)
}
