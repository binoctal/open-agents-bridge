package delegation

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/session"
)

// The rig is a bridge in miniature for one test: a record store, a worktree of
// a real git repository, a session manager whose engine is the stand-in
// process, and a round manager wired to all of it.

// testTimeout bounds every wait of a test: a round that does not end by then
// is a hang, not a slow machine.
const testTimeout = 30 * time.Second

// The two markers of the fake git hooks.
const (
	hookCommitRefused = "fake pre-commit hook: refused"
	hookPushRefused   = "fake pre-push hook: refused"
)

type rig struct {
	t        *testing.T
	dir      string
	cfgDir   string
	store    *Store
	sessions *session.Manager
	m        *Manager
	eng      *fakeEngine
	hooks    *fakeHooks
	decider  *fakeDecider
	tree     *workspace.Tree
	repo     string
	id       string

	cfgMu sync.Mutex
	// pulledFor are the projects the config was pulled for, in order.
	pulledFor []string
	// pulledNames are the profile names each pull asked for, in order.
	pulledNames [][]string
	cfg         *Config
	pullErr     error
	pulls       atomic.Int32

	seq      int
	restores []func()
}

// newRig makes a rig: a repository, a delegation with its workspace, and a
// manager started over them. changes touch what the bridge run is made with
// before it starts.
func newRig(t *testing.T, changes ...func(*rig, *Options)) *rig {
	t.Helper()
	// A home of the test's own: git reads no config of the machine, so a
	// signing key, a global hook or a URL rewrite of the user cannot change
	// what the worktree and the terminals do.
	home := t.TempDir()
	t.Setenv("HOME", home)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OA_REPLAY_SHIM", exe)
	t.Setenv("OA_REPLAY_SHIM_ARGS", "-test.run=^TestDelegationEngineHelper$")
	t.Setenv("OA_REPLAY_SCRIPT", "")

	// The records and the worktrees live under the config directory, as they
	// do in a real bridge.
	r := &rig{
		t:       t,
		dir:     t.TempDir(),
		cfgDir:  t.TempDir(),
		hooks:   &fakeHooks{},
		decider: &fakeDecider{},
		cfg:     validConfig(),
	}
	r.store = NewStore(r.cfgDir)
	t.Setenv(fakeEngineDirEnv, r.dir)
	r.shorten()
	r.eng = newFakeEngine(t)

	r.repo = r.newRepo()
	tree, err := workspace.CreateWorktree(r.cfgDir, r.repo, "demo")
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	r.tree = tree
	id, err := r.store.MintID()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.Create(Delegation{
		ID: id, Name: "demo", RepoKey: tree.RepoKey, SourceRepo: tree.SourceRepo,
		Workspace: tree.Path, Branch: tree.Branch, BaseCommit: tree.BaseCommit, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	r.id = id

	r.sessions = session.NewManager()
	options := Options{
		Store:      r.store,
		Sessions:   r.sessions,
		Engines:    registryOf(r.eng),
		PullConfig: r.pull,
		ProcessEnv: r.processEnv(),
		Decide:     r.decider,
		Hooks:      r.hooks,
	}
	for _, change := range changes {
		change(r, &options)
	}
	r.m, err = NewManager(options)
	if err != nil {
		t.Fatal(err)
	}
	r.sessions.SetOutputCallback(r.m.HandleSessionMessage)
	if err := r.m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Cleanups run last in first out: the sessions close before the time
	// limits go back and before a directory of the test disappears.
	t.Cleanup(func() {
		r.m.Stop()
		r.sessions.StopAll()
		if t.Failed() {
			r.dump("the test failed")
		}
		for _, restore := range r.restores {
			restore()
		}
	})
	return r
}

// shorten makes the limits of a round those of a test.
func (r *rig) shorten() {
	swap(r, &ProbeTimeout, 5*time.Second)
	swap(r, &StartTimeout, 15*time.Second)
	swap(r, &CancelGrace, 3*time.Second)
	swap(r, &StopWait, 5*time.Second)
	swap(r, &HeartbeatAfter, 400*time.Millisecond)
	swap(r, &TextLineGap, 40*time.Millisecond)
	// One configured minute lasts 200 ms: the settings say thirty, so a
	// round has six seconds unless a test says otherwise.
	r.setLimit(200 * time.Millisecond)
}

// setLimit makes one configured minute last d.
func (r *rig) setLimit(d time.Duration) { swap(r, &timeoutUnit, d) }

// swap sets a package variable for the life of the rig's test.
func swap[T any](r *rig, ptr *T, v T) {
	old := *ptr
	*ptr = v
	r.restores = append(r.restores, func() { *ptr = old })
}

// setIdle makes the adapter's turn watchdog fire after d without activity.
func (r *rig) setIdle(d time.Duration) {
	r.t.Setenv("OPEN_AGENTS_TURN_IDLE_TIMEOUT", d.String())
}

// processEnv is the environment of the bridge process: a path, a home, no
// identity of any kind.
func (r *rig) processEnv() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"LANG=C.UTF-8",
		"GIT_CONFIG_NOSYSTEM=1",
	}
}

// newRepo makes a git repository with one commit, a remote that is itself and
// an identity of its own.
func (r *rig) newRepo() string {
	r.t.Helper()
	repo := r.t.TempDir()
	git := func(args ...string) {
		r.t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("init", "-q", ".")
	git("config", "user.name", "Delegate Test")
	git("config", "user.email", "delegate@example.invalid")
	git("config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n"), 0o600); err != nil {
		r.t.Fatal(err)
	}
	git("add", "README.md")
	git("commit", "-q", "-m", "init")
	// A remote, so that a push gets as far as its hook.
	git("remote", "add", "origin", repo)
	return repo
}

func (r *rig) pull(_ context.Context, project string, profileNames ...string) (*Config, error) {
	r.pulls.Add(1)
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	r.pulledFor = append(r.pulledFor, project)
	r.pulledNames = append(r.pulledNames, append([]string{}, profileNames...))
	return r.cfg, r.pullErr
}

func (r *rig) config() *Config {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	return r.cfg
}

// setConfig replaces what the next pull returns.
func (r *rig) setConfig(cfg *Config) {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	r.cfg, r.pullErr = cfg, nil
}

func (r *rig) setPullErr(err error) {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	r.pullErr = err
}

// copyConfig returns a copy of the current config that a test may change.
func (r *rig) copyConfig() *Config {
	src := r.config()
	cfg := &Config{Settings: src.Settings, Profiles: map[string]Profile{}}
	for role, p := range src.Profiles {
		env := map[string]string{}
		for k, v := range p.Env {
			env[k] = v
		}
		p.Env = env
		cfg.Profiles[role] = p
	}
	return cfg
}

// delegation registers one more delegation of the test's repository, with a
// worktree of its own, and returns its id.
func (r *rig) delegation(name string) string {
	r.t.Helper()
	tree, err := workspace.CreateWorktree(r.cfgDir, r.repo, name)
	if err != nil {
		r.t.Fatalf("CreateWorktree(%s): %v", name, err)
	}
	id, err := r.store.MintID()
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.store.Create(Delegation{
		ID: id, Name: name, RepoKey: tree.RepoKey, SourceRepo: tree.SourceRepo,
		Workspace: tree.Path, Branch: tree.Branch, BaseCommit: tree.BaseCommit, CreatedAt: time.Now(),
	}); err != nil {
		r.t.Fatal(err)
	}
	return id
}

// plan writes what the prompts of a role get.
func (r *rig) plan(role, text string) {
	r.t.Helper()
	r.write(role+".script", text)
}

// script is one section of a plan: a first line that names the section — a
// marker the prompt holds — and the directives under it, indented.
func script(lines ...string) string { return strings.Join(lines, "\n\t") }

// plans joins sections into one plan. The lines of the section whose marker
// is "" are what a prompt with no section of its own gets.
func plans(sections ...string) string { return strings.Join(sections, "\n") }

// proc writes what the processes of a role report about themselves.
func (r *rig) proc(role, text string) {
	r.t.Helper()
	r.write(role+".proc", text)
}

func (r *rig) write(name, text string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// submit queues a round. opts change the request.
func (r *rig) submit(role, message string, opts ...func(*Request)) *Ticket {
	r.t.Helper()
	r.seq++
	req := Request{
		DelegationID: r.id,
		Role:         role,
		Message:      message,
		RequestID:    fmt.Sprintf("req-%d", r.seq),
	}
	for _, opt := range opts {
		opt(&req)
	}
	req.Message = wellFormed(req)
	tk, err := r.m.Submit(req)
	if err != nil {
		r.t.Fatalf("Submit(%s): %v", role, err)
	}
	return tk
}

// wellFormed wraps a test's bare message in the sections the brief check
// asks of its kind of round (ADR 0007), keeping the message inside, so the
// tests about something else need not spell briefs out. A message that has
// sections of its own is left as it is.
func wellFormed(req Request) string {
	if strings.Contains(req.Message, "【") {
		return req.Message
	}
	m := req.Message
	switch BriefKindOf(req) {
	case BriefExplore:
		return m + "\n【用户原话】" + m + "\n【要回答的问题】\nQ1 " + m
	case BriefReviewer:
		return m + "\n【完成标准】\n" + rigCriterion + "\n【改动文件】\n（见执行者结果）"
	}
	// The message leads, so a test can still find "任务：<message>" in the
	// prompt. The criterion stays the same from round to round: it is frozen
	// once the first implementer round is taken.
	return m + "\n【用户原话】" + m + "\n【完成标准】\n" + rigCriterion
}

// asked is what a role's round sends for a bare test message, after the
// rig wrapped it.
func asked(role, message string) string {
	if role == RoleImplementer {
		return ImplementerNote + wellFormed(Request{Role: role, Message: message})
	}
	return wellFormed(Request{Role: role, Message: message})
}

const rigCriterion = "C1 做完这件事——怎么验：看结果"

// briefOf is wellFormed for a message that has text: a blank one is left
// blank, for the tests of what an empty task is refused with.
func briefOf(req Request) string {
	if strings.TrimSpace(req.Message) == "" {
		return req.Message
	}
	return wellFormed(req)
}

// to sends the round to another delegation of the test.
func to(id string) func(*Request) {
	return func(req *Request) { req.DelegationID = id }
}

func fresh(req *Request)       { req.Fresh = true }
func keepRunning(req *Request) { req.KeepRunning = true }
func asRequest(id string) func(*Request) {
	return func(req *Request) { req.RequestID = id }
}

// withHost is what a main session that inherited an interface host sends.
func withHost(host string) func(*Request) {
	return func(req *Request) { req.CommanderHost = host }
}

// wait ends when the round is over and returns its result.
func (r *rig) wait(tk *Ticket) Result {
	r.t.Helper()
	select {
	case <-tk.Done():
		return tk.Result()
	case <-time.After(testTimeout):
		r.dump("round " + strconv.Itoa(tk.Number()) + " did not end")
		r.t.Fatalf("round %d did not end in %s", tk.Number(), testTimeout)
		return Result{}
	}
}

// waitFor polls a condition; a condition that never holds ends the test with
// everything the rig knows.
func (r *rig) waitFor(what string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(testTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			r.dump("waiting for: " + what)
			r.t.Fatalf("gave up waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// sleep pauses a test for a moment.
func (r *rig) sleep(d time.Duration) {
	time.Sleep(d)
}

// dump prints what the engine processes did and what the records say, for a
// test that failed.
func (r *rig) dump(why string) {
	r.t.Helper()
	r.t.Logf("--- rig dump: %s ---", why)
	for _, role := range DelegatedRoles {
		for _, p := range r.logs(role) {
			for _, ev := range p.events {
				r.t.Logf("engine %s.%d %s", p.role, p.n, mustJSON(ev))
			}
		}
	}
	if snap, err := r.m.Snapshot(r.id); err == nil {
		r.t.Logf("snapshot %s", mustJSON(snap))
	}
	runs, _ := r.store.Runs(r.id)
	for _, run := range runs {
		r.t.Logf("record %s", mustJSON(run))
		events, _ := r.store.ReadEvents(r.id, run.Number)
		for _, ev := range events {
			r.t.Logf("  event %s", ev.Line)
		}
	}
	for _, s := range r.sessions.List() {
		r.t.Logf("session %s status=%v local=%v", s.ID, s.Status, s.IsLocalOnly())
	}
}

// fakeProcess is one engine process as it left its trace.
type fakeProcess struct {
	role   string
	n      int
	events []fakeEvent
	// env holds every name the process ran with: the value of the test's own
	// variables, "" for any other.
	env map[string]string
}

// logs returns the processes of a role, oldest first. A process counts from
// the first line of its log.
func (r *rig) logs(role string) []*fakeProcess {
	matches, _ := filepath.Glob(filepath.Join(r.dir, role+".[0-9]*.log"))
	var out []*fakeProcess
	for _, path := range matches {
		base := strings.TrimSuffix(filepath.Base(path), ".log")
		_, nStr, _ := strings.Cut(base, ".")
		n, _ := strconv.Atoi(nStr)
		p := &fakeProcess{role: role, n: n, env: map[string]string{}}
		for _, line := range readLines(path) {
			var ev fakeEvent
			if json.Unmarshal([]byte(line), &ev) == nil {
				p.events = append(p.events, ev)
			}
		}
		for _, line := range readLines(filepath.Join(r.dir, base+".env")) {
			name, value, _ := strings.Cut(line, "=")
			p.env[name] = value
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].n < out[j].n })
	return out
}

// readLines returns the whole lines of a file; a missing file has none.
func readLines(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// count is how many processes a role started.
func (r *rig) count(role string) int { return len(r.logs(role)) }

// waitProcesses waits until a role started n processes and they logged their
// start.
func (r *rig) waitProcesses(role string, n int) {
	r.waitFor(fmt.Sprintf("%d processes of %s", n, role), func() bool {
		procs := r.logs(role)
		if len(procs) < n {
			return false
		}
		for _, p := range procs[:n] {
			if find(p.events, "start") == nil {
				return false
			}
		}
		return true
	})
}

// waitIdle waits until no round runs and nothing is queued.
func (r *rig) waitIdle() {
	r.waitFor("no round running", func() bool { return r.m.Running(r.id) == 0 })
}

// find returns the first event of a kind, or nil.
func find(events []fakeEvent, ev string) *fakeEvent {
	for i := range events {
		if events[i].Ev == ev {
			return &events[i]
		}
	}
	return nil
}

// findAll returns the events of a kind.
func findAll(events []fakeEvent, ev string) []fakeEvent {
	var out []fakeEvent
	for _, e := range events {
		if e.Ev == ev {
			out = append(out, e)
		}
	}
	return out
}

// turnSpan is one turn as the engine logged it: from the prompt to the end.
type turnSpan struct {
	process int
	start   int64
	end     int64
	prompt  string
	reason  string
}

// turns returns every turn of a role, in the order they began. The probe
// turns are left out. A turn that never ended has end 0.
func (r *rig) turns(role string, withProbes bool) []turnSpan {
	var spans []turnSpan
	for _, p := range r.logs(role) {
		var cur *turnSpan
		for _, ev := range p.events {
			switch ev.Ev {
			case "prompt":
				if cur != nil {
					spans = append(spans, *cur)
				}
				cur = &turnSpan{process: p.n, start: ev.At, prompt: ev.Text}
			case "end":
				if cur != nil {
					cur.end, cur.reason = ev.At, ev.Text
				}
			case "cancel":
				if cur != nil {
					cur.reason = "cancel: " + ev.Text
				}
			}
		}
		if cur != nil {
			spans = append(spans, *cur)
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	if withProbes {
		return spans
	}
	var kept []turnSpan
	for _, s := range spans {
		if s.prompt != probePrompt {
			kept = append(kept, s)
		}
	}
	return kept
}

// prompts is what a role was asked, probes left out.
func (r *rig) prompts(role string) []string {
	var out []string
	for _, s := range r.turns(role, false) {
		out = append(out, s.prompt)
	}
	return out
}

// permissions is what a role asked to be allowed and the option it got back.
func (r *rig) permissions(role string) []fakeEvent {
	var out []fakeEvent
	for _, p := range r.logs(role) {
		out = append(out, findAll(p.events, "perm")...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

// terminals is what a role ran through the bridge.
func (r *rig) terminals(role string) []fakeEvent {
	var out []fakeEvent
	for _, p := range r.logs(role) {
		out = append(out, findAll(p.events, "terminal")...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

// lines is what a record kept of a round.
func (r *rig) lines(n int) []string {
	r.t.Helper()
	events, err := r.store.ReadEvents(r.id, n)
	if err != nil {
		r.t.Fatalf("ReadEvents(%d): %v", n, err)
	}
	var out []string
	for _, ev := range events {
		if ev.Line != "" {
			out = append(out, ev.Line)
		}
	}
	return out
}

// run reads the record of a round.
func (r *rig) run(n int) Run {
	r.t.Helper()
	run, err := r.store.LoadRun(r.id, n)
	if err != nil {
		r.t.Fatalf("LoadRun(%d): %v", n, err)
	}
	return run
}

// runOf reads the record of a round of a delegation.
func (r *rig) runOf(id string, n int) Run {
	r.t.Helper()
	run, err := r.store.LoadRun(id, n)
	if err != nil {
		r.t.Fatalf("LoadRun(%s, %d): %v", id, n, err)
	}
	return run
}

// events are the events a record kept of a round, lines or not.
func (r *rig) events(n int) []Event {
	r.t.Helper()
	events, err := r.store.ReadEvents(r.id, n)
	if err != nil {
		r.t.Fatalf("ReadEvents(%d): %v", n, err)
	}
	return events
}

// recordFiles is the text of every file under the record directory of the
// delegation: what this machine keeps of it.
func (r *rig) recordFiles(id string) string {
	r.t.Helper()
	var out strings.Builder
	root := r.store.Dir(id)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out.WriteString(path)
		out.WriteString("\n")
		out.Write(data)
		out.WriteString("\n")
		return nil
	})
	if err != nil {
		r.t.Fatalf("read the records of %s: %v", id, err)
	}
	return out.String()
}

// promptFile reads what was sent to the model of a round.
func (r *rig) promptFile(n int, role string) string {
	r.t.Helper()
	data, err := os.ReadFile(strings.TrimSuffix(r.store.RunPath(r.id, n, role), ".json") + ".prompt.md")
	if err != nil {
		r.t.Fatalf("read prompt of round %d: %v", n, err)
	}
	return string(data)
}

// assertStatus fails unless the round ended with a status.
func assertStatus(t *testing.T, res Result, status string) {
	t.Helper()
	if res.Status != status {
		t.Fatalf("status = %q (%s), want %q", res.Status, res.Reason, status)
	}
}

// fakeDecider is the local policy of the rig: it allows everything with the
// request's own allow-once option unless a test says otherwise for what a
// request is about.
type fakeDecider struct {
	mu sync.Mutex
	// asked is every request, with the preset it was decided under.
	asked []askedPermission
	// answers are keyed by a substring of the command or the path.
	answers map[string]fakeAnswer
	// refuseAll, when set, refuses everything with it.
	refuseAll string
	// workspace and preset are what the last decision was asked with.
	workspace string
	preset    string
	// real, when set, hands every request to the real local policy (see
	// useRealPolicy).
	real bool
}

type askedPermission struct {
	req    protocol.PermissionRequest
	preset string
}

type fakeAnswer struct {
	allow  bool
	reason string
	// option is the option the policy names for an allowance; "" is the
	// request's own allow-once option.
	option string
}

// deny makes a request whose command or path holds mark refused with reason.
func (d *fakeDecider) deny(mark, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.answers == nil {
		d.answers = map[string]fakeAnswer{}
	}
	d.answers[mark] = fakeAnswer{allow: false, reason: reason}
}

// choose makes a request whose command or path holds mark allowed, with the
// policy naming option — the way a policy could name an option of another
// class, such as allow_always.
func (d *fakeDecider) choose(mark, option, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.answers == nil {
		d.answers = map[string]fakeAnswer{}
	}
	d.answers[mark] = fakeAnswer{allow: true, reason: reason, option: option}
}

// handToPolicy makes the rig decide with the real local policy.
func (d *fakeDecider) handToPolicy() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.real = true
}

// refuseEverything makes every request refused with reason.
func (d *fakeDecider) refuseEverything(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refuseAll = reason
}

func (d *fakeDecider) Decide(req protocol.PermissionRequest, scope policy.Scope, preset string) Decision {
	workspaceDir := scope.Root
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked = append(d.asked, askedPermission{req: req, preset: preset})
	d.workspace, d.preset = workspaceDir, preset
	if d.real {
		return Decision(policy.DecideIn(req, scope, preset))
	}
	if d.refuseAll != "" {
		return Decision{Allow: false, Reason: d.refuseAll}
	}
	about := subjectOf(req)
	// The longest matching mark wins, so "git push" can differ from "git".
	var mark string
	for m := range d.answers {
		if strings.Contains(about, m) && len(m) > len(mark) {
			mark = m
		}
	}
	if a, found := d.answers[mark]; found {
		if !a.allow {
			return Decision{Allow: false, Reason: a.reason}
		}
		option := a.option
		if option == "" {
			option = req.AllowOnceOption()
		}
		return Decision{OptionID: option, Allow: true, Reason: a.reason}
	}
	return Decision{OptionID: req.AllowOnceOption(), Allow: true, Reason: ""}
}

func (d *fakeDecider) askedRequests() []protocol.PermissionRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]protocol.PermissionRequest, 0, len(d.asked))
	for _, a := range d.asked {
		out = append(out, a.req)
	}
	return out
}

// subjectOf is what a permission request is about: its command, else its path.
func subjectOf(req protocol.PermissionRequest) string {
	if cmd, _ := req.ToolInput["command"].(string); cmd != "" {
		return cmd
	}
	for _, key := range []string{"file_path", "path", "notebook_path"} {
		if p, _ := req.ToolInput[key].(string); p != "" {
			return p
		}
	}
	return req.ToolName
}

// fakeHooks is the git-hook defence of the rig: it points git at a directory
// of hooks that refuse every commit and every push.
type fakeHooks struct {
	mu   sync.Mutex
	dirs []string
	// real, when set, writes the real git hooks of the policy.
	real bool
}

// useRealPolicy makes the rig decide every permission request with the real
// local policy and defend commits and pushes with the real git hooks. The
// policy's two roots — the home directory and the bridge configuration
// directory — point at the directories of this test, and go back to what they
// were when it ends.
func (r *rig) useRealPolicy() {
	r.t.Helper()
	home, cfgDir := policy.HomeDir, policy.BridgeConfigDir
	policy.HomeDir = func() string { return os.Getenv("HOME") }
	policy.BridgeConfigDir = func() string { return r.cfgDir }
	r.restores = append(r.restores, func() {
		policy.HomeDir, policy.BridgeConfigDir = home, cfgDir
	})
	r.decider.handToPolicy()
	r.hooks.mu.Lock()
	r.hooks.real = true
	r.hooks.mu.Unlock()
}

func (h *fakeHooks) Env(hooksDir string) []string {
	h.mu.Lock()
	real := h.real
	h.mu.Unlock()
	if real {
		return policy.HookEnv(hooksDir)
	}
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=" + hooksDir,
	}
}

func (h *fakeHooks) Install(hooksDir string, gitDirs []string) error {
	h.mu.Lock()
	h.dirs = append(h.dirs, hooksDir)
	real := h.real
	h.mu.Unlock()
	if real {
		return policy.InstallHooks(hooksDir, gitDirs...)
	}
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		return err
	}
	for hook, text := range map[string]string{"pre-commit": hookCommitRefused, "pre-push": hookPushRefused} {
		script := "#!/bin/sh\necho '" + text + "'\nexit 1\n"
		if err := os.WriteFile(filepath.Join(hooksDir, hook), []byte(script), 0o700); err != nil {
			return err
		}
	}
	return nil
}

func (h *fakeHooks) installed() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.dirs...)
}
