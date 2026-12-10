package delegation

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Record limits: an event, an answer and a result each have a cap, and what
// was cut is marked.
const (
	// MaxEventTextChars bounds the free text of one event.
	MaxEventTextChars = 2000
	// MaxEventsPerRound bounds the events kept of one round.
	MaxEventsPerRound = 5000
	// MaxFinalFileChars bounds the full answer kept in the record file.
	MaxFinalFileChars = 200000
	// TruncatedMark closes a text that was cut.
	TruncatedMark = "…（已截断）"
	// HiddenMark replaces a credential value wherever one is found.
	HiddenMark = "〔凭据已隐藏〕"
)

// Errors of the record store.
var (
	ErrNotFound      = errors.New("委托记录不存在")
	ErrRunOver       = errors.New("这一轮已经结束")
	ErrExists        = errors.New("委托记录已存在")
	ErrTooManyEvents = errors.New("这一轮的事件太多，后面的不再记录")
	ErrBadID         = errors.New("委托编号格式不对")
)

// Event is one line of a round's event stream. Line is what a person reads —
// the event stream on standard error and `delegate log` print it as it is —
// and the other fields are what happened. An event keeps a summary of a tool
// call (its name and a cut input), never a tool's output.
type Event struct {
	At       time.Time `json:"at"`
	OffsetMs int64     `json:"offsetMs"`
	// Type is one of the five of the event stream (EventRead, EventEdit,
	// EventRun, EventDeny or the role's name), "head"/"foot" for the lines
	// that open and close a round, "heartbeat", or "decision".
	Type    string `json:"type"`
	Line    string `json:"line"`
	Tool    string `json:"tool,omitempty"`
	Path    string `json:"path,omitempty"`
	Command string `json:"command,omitempty"`
	Input   string `json:"input,omitempty"`
	// Text is the model's answer text the line was taken from, cut.
	Text string `json:"text,omitempty"`
	// Outcome is 通过 / 失败 / 中断 / 被拒 for a tool call that ended.
	Outcome string `json:"outcome,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Decision is "allow" or "deny" for a permission decision. An allowed
	// decision has no line of its own: the call it released has one.
	Decision string `json:"decision,omitempty"`
}

// Store keeps the records of the delegations on this machine under
// <配置目录>/delegations. Nothing here is ever sent anywhere, and nothing is
// ever cleaned up by the bridge.
type Store struct {
	root      string
	configDir string
	mu        sync.Mutex
	// hide replaces credential values before anything reaches a file.
	hide *Redactor
}

// NewStore returns the store of a config directory.
func NewStore(configDir string) *Store {
	return &Store{root: filepath.Join(configDir, "delegations"), configDir: configDir}
}

// Root is where the records live.
func (s *Store) Root() string { return s.root }

// ConfigDir is the bridge's private configuration directory the store was
// made from. The locked-decisions integrity snapshots live there too.
func (s *Store) ConfigDir() string { return s.configDir }

// Dir is the record directory of one delegation.
func (s *Store) Dir(id string) string { return filepath.Join(s.root, id) }

// SetRedactor makes every text written from now on replace the credential
// values the redactor knows.
func (s *Store) SetRedactor(r *Redactor) {
	s.mu.Lock()
	s.hide = r
	s.mu.Unlock()
}

// HiddenValues are the values the store closes in every text now.
func (s *Store) HiddenValues() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hide == nil {
		return nil
	}
	return append([]string(nil), s.hide.values...)
}

// text is v with every known credential value closed. The redactor may be
// replaced while another goroutine writes a record, so it is read under the
// lock; a redactor's values never change after it was made.
func (s *Store) text(v string) string {
	s.mu.Lock()
	hide := s.hide
	s.mu.Unlock()
	return hide.Text(v)
}

// NewID mints a delegation id: dl- plus six lower-case letters and digits.
func NewID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 0, 9)
	out = append(out, 'd', 'l', '-')
	for i := 0; i < 6; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			// The system random source is out of order; time still makes the
			// id unique, and ValidID holds.
			n = big.NewInt(time.Now().UnixNano() % int64(len(alphabet)))
			time.Sleep(time.Microsecond)
		}
		out = append(out, alphabet[n.Int64()])
	}
	return string(out)
}

// MintID returns an id no record uses yet.
func (s *Store) MintID() (string, error) {
	for i := 0; i < 20; i++ {
		id := NewID()
		if _, err := os.Stat(s.Dir(id)); err != nil {
			if os.IsNotExist(err) {
				return id, nil
			}
			return "", err
		}
	}
	return "", errors.New("短时间内没能分配出委托编号，请重试")
}

// Create writes a new delegation record. The id must be free.
func (s *Store) Create(d Delegation) error {
	if !ValidID(d.ID) {
		return ErrBadID
	}
	d.Schema = Schema
	if _, err := os.Stat(s.file(d.ID, "delegation.json")); err == nil {
		return ErrExists
	} else if !os.IsNotExist(err) {
		return err
	}
	return s.writeJSON(d.ID, "delegation.json", d)
}

// Load reads a delegation record.
func (s *Store) Load(id string) (Delegation, error) {
	var d Delegation
	if !ValidID(id) {
		return d, ErrBadID
	}
	err := s.readJSON(id, "delegation.json", &d)
	return d, err
}

// Save rewrites a delegation record.
func (s *Store) Save(d Delegation) error {
	if !ValidID(d.ID) {
		return ErrBadID
	}
	d.Schema = Schema
	return s.writeJSON(d.ID, "delegation.json", d)
}

// List returns every delegation record, oldest first.
func (s *Store) List() ([]Delegation, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Delegation
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		d, err := s.Load(e.Name())
		if err != nil {
			// A record that cannot be read is reported, not skipped silently:
			// the id is taken and its worktree may still exist.
			return out, fmt.Errorf("委托 %s 的记录读不了：%w", e.Name(), err)
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func runBase(n int, role string) string { return strconv.Itoa(n) + "-" + role }

// RunPath is the result record of one round.
func (s *Store) RunPath(id string, n int, role string) string {
	return s.file(id, "runs", runBase(n, role)+".json")
}

// SaveRun writes the result record of a round.
func (s *Store) SaveRun(run Run) error {
	if !ValidID(run.DelegationID) || !IsDelegatedRole(run.Role) || run.Number < 1 {
		return fmt.Errorf("轮次记录的字段不合法")
	}
	run.Schema = Schema
	return s.writeJSON(run.DelegationID, filepath.Join("runs", runBase(run.Number, run.Role)+".json"), run)
}

// LoadRun reads one round by its number.
func (s *Store) LoadRun(id string, n int) (Run, error) {
	var run Run
	if !ValidID(id) {
		return run, ErrBadID
	}
	role, err := s.runRole(id, n)
	if err != nil {
		return run, err
	}
	err = s.readJSON(id, filepath.Join("runs", runBase(n, role)+".json"), &run)
	return run, err
}

// runRole finds which role ran round n.
func (s *Store) runRole(id string, n int) (string, error) {
	for _, role := range DelegatedRoles {
		if _, err := os.Stat(s.RunPath(id, n, role)); err == nil {
			return role, nil
		}
	}
	return "", ErrNotFound
}

// Runs returns the rounds of a delegation in order.
func (s *Store) Runs(id string) ([]Run, error) {
	if !ValidID(id) {
		return nil, ErrBadID
	}
	entries, err := os.ReadDir(filepath.Join(s.Dir(id), "runs"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Run
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		var run Run
		if err := s.readJSON(id, filepath.Join("runs", name), &run); err != nil {
			return out, err
		}
		out = append(out, run)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

// FindRequest returns the round a caller's requestId already produced.
func (s *Store) FindRequest(id, requestID string) (Run, error) {
	if requestID == "" {
		return Run{}, ErrNotFound
	}
	runs, err := s.Runs(id)
	if err != nil {
		return Run{}, err
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].RequestID == requestID {
			return runs[i], nil
		}
	}
	return Run{}, ErrNotFound
}

// AppendEvent adds one line to a round's event stream. A round that is over
// takes no more events: whatever arrives after the end is dropped here.
func (s *Store) AppendEvent(id string, n int, ev Event) error {
	run, err := s.LoadRun(id, n)
	if err != nil {
		return err
	}
	if run.Finished {
		return ErrRunOver
	}
	return s.appendEvent(id, run.Role, n, ev)
}

// appendEvent writes without the over-check — for the lines that close a
// round, which are written before the record is marked over.
func (s *Store) appendEvent(id, role string, n int, ev Event) error {
	if ev.Line == "" && ev.Type != TypeDecision {
		return nil
	}
	blob, err := json.Marshal(s.Hide(ev))
	if err != nil {
		return err
	}
	blob = append(blob, '\n')
	path := s.file(id, "runs", runBase(n, role)+".jsonl")
	if err := s.mkdir(filepath.Dir(path)); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(blob)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// Hide returns the event as it is kept and as it may be handed out live: every
// text closed where it carries a credential, every field cut at its cap. The
// closing comes first: a cut could otherwise leave the start of a credential.
func (s *Store) Hide(ev Event) Event {
	ev.Tool = s.text(ev.Tool)
	ev.Path = s.text(ev.Path)
	ev.Command = Cut(s.text(ev.Command), MaxEventTextChars)
	ev.Input = Cut(s.text(ev.Input), MaxEventTextChars)
	ev.Text = Cut(s.text(ev.Text), MaxEventTextChars)
	ev.Outcome = s.text(ev.Outcome)
	ev.Reason = Cut(s.text(ev.Reason), MaxEventTextChars)
	ev.Line = s.text(ev.Line)
	return ev
}

// Hidden returns v with every text in it closed where it carries a
// credential — the same treatment a record gets — so that what a caller
// receives live is what the record keeps. v is returned as it is when it
// cannot be encoded.
func Hidden[T any](s *Store, v T) T {
	blob, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var generic any
	if err := json.Unmarshal(blob, &generic); err != nil {
		return v
	}
	blob, err = json.Marshal(s.closed(generic))
	if err != nil {
		return v
	}
	var out T
	if err := json.Unmarshal(blob, &out); err != nil {
		return v
	}
	return out
}

// ReadEvents returns the event lines of a round, oldest first. A last line
// that does not parse was cut off by a crash; it is left out.
func (s *Store) ReadEvents(id string, n int) ([]Event, error) {
	if !ValidID(id) {
		return nil, ErrBadID
	}
	role, err := s.runRole(id, n)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.file(id, "runs", runBase(n, role)+".jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Event
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		var ev Event
		if json.Unmarshal([]byte(line), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out, nil
}

// WritePrompt keeps the prompt a round was started with, as it was sent.
func (s *Store) WritePrompt(id string, n int, role, prompt string) error {
	if !IsDelegatedRole(role) {
		return fmt.Errorf("角色不合法")
	}
	return s.writeText(id, filepath.Join("runs", runBase(n, role)+".prompt.md"), prompt)
}

// WriteFinal keeps the full answer of a round, cut at its cap and marked.
func (s *Store) WriteFinal(id string, n int, role, answer string) error {
	if !IsDelegatedRole(role) {
		return fmt.Errorf("角色不合法")
	}
	// Closed before it is cut: a cut could otherwise leave the start of a
	// credential in the file.
	return s.write(id, filepath.Join("runs", runBase(n, role)+".final.md"),
		[]byte(Cut(s.text(answer), MaxFinalFileChars)))
}

// ReadPrompt reads back the prompt a round was started with, "" when there
// is none.
func (s *Store) ReadPrompt(id string, n int) (string, error) {
	if !ValidID(id) {
		return "", ErrBadID
	}
	role, err := s.runRole(id, n)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(s.file(id, "runs", runBase(n, role)+".prompt.md"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(data), nil
}

// ReadFinal reads back the full answer of a round (for `delegate log`).
func (s *Store) ReadFinal(id string, n int) (string, error) {
	if !ValidID(id) {
		return "", ErrBadID
	}
	role, err := s.runRole(id, n)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(s.file(id, "runs", runBase(n, role)+".final.md"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(data), nil
}

// SweepInterrupted marks what a stopped bridge left behind. A round that was
// waiting or running when the bridge went away is "interrupted"; nothing is
// ever rerun. It returns the rounds it changed.
func (s *Store) SweepInterrupted(now time.Time) ([]Run, error) {
	list, err := s.List()
	if err != nil {
		return nil, err
	}
	var changed []Run
	for _, d := range list {
		runs, err := s.Runs(d.ID)
		if err != nil {
			return changed, err
		}
		for _, run := range runs {
			if run.Status != StatusQueued && run.Status != StatusRunning {
				continue
			}
			run.Status = StatusInterrupted
			run.Reason = reasonInterrupted
			run.EndedAt = &now
			run.Finished = true
			if run.StartedAt != nil {
				run.ElapsedMs = now.Sub(*run.StartedAt).Milliseconds()
			}
			if err := s.SaveRun(run); err != nil {
				return changed, err
			}
			changed = append(changed, run)
		}
	}
	return changed, nil
}

func (s *Store) file(id string, parts ...string) string {
	return filepath.Join(append([]string{s.Dir(id)}, parts...)...)
}

func (s *Store) mkdir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// The mode above is masked by the umask only by clearing bits, so 0700
	// holds; a directory that existed with wider permissions is tightened.
	return os.Chmod(dir, 0o700)
}

func (s *Store) writeJSON(id string, name string, v any) error {
	// A record goes through a generic form so that every text in it — the
	// answer, a reason, a path — is closed where it carries a credential.
	var generic any
	blob, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(blob, &generic); err != nil {
		return err
	}
	blob, err = json.MarshalIndent(s.closed(generic), "", "  ")
	if err != nil {
		return err
	}
	blob = append(blob, '\n')
	return s.write(id, name, blob)
}

func (s *Store) writeText(id string, name, text string) error {
	return s.write(id, name, []byte(s.text(text)))
}

// write puts a file in place whole: it is written next to its target and
// renamed over it, so a reader never sees half of it and a crash leaves the
// old file or none.
func (s *Store) write(id, name string, data []byte) error {
	if !ValidID(id) {
		return ErrBadID
	}
	path := s.file(id, name)
	if err := s.mkdir(filepath.Dir(path)); err != nil {
		return err
	}
	tmp := path + ".tmp-" + NewID()
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	return os.Rename(tmp, path)
}

func (s *Store) readJSON(id, name string, v any) error {
	data, err := os.ReadFile(s.file(id, name))
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("记录 %s 读不懂：%w", name, err)
	}
	return nil
}

// closed replaces credential values in every string of a decoded value.
func (s *Store) closed(v any) any {
	switch t := v.(type) {
	case string:
		return s.text(t)
	case []any:
		for i, item := range t {
			t[i] = s.closed(item)
		}
	case map[string]any:
		for k, item := range t {
			t[k] = s.closed(item)
		}
	}
	return v
}

// Cut shortens a text to at most max characters and marks it when it cut.
func Cut(text string, max int) string {
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	return string(runes[:max]) + TruncatedMark
}

// Redactor replaces credential values in any text before it is stored.
type Redactor struct{ values []string }

// NewRedactor keeps the values worth hiding: at least four characters, so a
// short value cannot turn ordinary words into marks.
func NewRedactor(values []string) *Redactor {
	var kept []string
	seen := map[string]bool{}
	for _, v := range values {
		// Values are added again every round; each is kept once.
		if len([]rune(v)) >= 4 && !seen[v] {
			seen[v] = true
			kept = append(kept, v)
		}
	}
	// Longest first, so a value that contains another is replaced whole.
	sort.Slice(kept, func(i, j int) bool { return len(kept[i]) > len(kept[j]) })
	return &Redactor{values: kept}
}

// Text returns s with every known value replaced. It does not allocate when
// there is nothing to replace.
func (r *Redactor) Text(s string) string {
	if r == nil {
		return s
	}
	for _, v := range r.values {
		s = strings.ReplaceAll(s, v, HiddenMark)
	}
	return s
}

// Knows tells whether the redactor holds any value.
func (r *Redactor) Knows() bool { return r != nil && len(r.values) > 0 }
