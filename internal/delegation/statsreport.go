package delegation

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// The stats channel (ADR 0003): the one outlet of a delegation to the cloud.
// It carries numbers and labels of rounds that ended — never a prompt, an
// answer, a reason, a file name or a command — so the web can show what
// delegation costs and how often it works. A delegated session itself still
// has no outlet; this reads the round records the bridge already wrote.

// RunStatsPath is the device-token route the round stats go to.
const RunStatsPath = "/api/bridge/delegation-runs"

// ExperimentsPath is the device-token route experiment results go to.
const ExperimentsPath = "/api/bridge/delegation-experiments"

// MaxRunStatsPerPost is the cap of one upload; the API refuses more.
const MaxRunStatsPerPost = 200

// StatsPostTimeout bounds one upload.
var StatsPostTimeout = 15 * time.Second

// Caps of the free-text labels; the API enforces the same.
const (
	maxStatName    = 64
	maxStatModel   = 128
	maxStatProject = 128
)

// StatPoster is the part of the cloud client an upload needs.
type StatPoster interface {
	PostWithStatusTimeout(path string, body any, timeout time.Duration) ([]byte, int, error)
}

// RunStat is one ended round as the stats channel carries it.
type RunStat struct {
	DelegationID        string    `json:"delegationId"`
	DelegationName      string    `json:"delegationName"`
	DelegationTitle     string    `json:"delegationTitle,omitempty"`
	Project             string    `json:"project,omitempty"`
	Run                 int       `json:"run"`
	Role                string    `json:"role"`
	Status              string    `json:"status"`
	Source              string    `json:"source"`
	Session             string    `json:"session,omitempty"`
	Model               string    `json:"model,omitempty"`
	ConfiguredModel     string    `json:"configuredModel,omitempty"`
	AuthKind            string    `json:"authKind,omitempty"`
	StartedAt           string    `json:"startedAt,omitempty"`
	EndedAt             string    `json:"endedAt,omitempty"`
	ElapsedMs           int64     `json:"elapsedMs"`
	LimitMs             int64     `json:"limitMs"`
	Usage               *StatUsed `json:"usage"`
	FilesChangedCount   int       `json:"filesChangedCount"`
	CommandsDeniedCount int       `json:"commandsDeniedCount"`
	Verdict             string    `json:"verdict,omitempty"`
	// Explore marks a read-only explore round; VerifyExitCode is the exit of
	// the verify command after the round, nil when it did not run.
	Explore        bool `json:"explore,omitempty"`
	VerifyExitCode *int `json:"verifyExitCode,omitempty"`
	// LoopSignalCount is how many loop signals the round raised.
	LoopSignalCount int `json:"loopSignalCount,omitempty"`
	// How clear the commander's briefs were (ADR 0007): the questions the
	// implementer handed back, the criteria the acceptor could not verify,
	// and how many briefs of the delegation the check refused so far (a
	// running total, read as the largest per delegation).
	Readback          bool `json:"readback,omitempty"`
	EscalationCount   int  `json:"escalationCount,omitempty"`
	UnverifiableCount int  `json:"unverifiableCount,omitempty"`
	BriefRefusals     int  `json:"briefRefusals,omitempty"`
	// QuotaPauses is how many times the round waited for the engine's
	// usage budget (ADR 0008).
	QuotaPauses int `json:"quotaPauses,omitempty"`
}

// StatUsed is the usage of one round on the stats channel.
type StatUsed struct {
	InputTokens  int      `json:"inputTokens"`
	OutputTokens int      `json:"outputTokens"`
	CacheRead    int      `json:"cacheRead"`
	CacheWrite   int      `json:"cacheWrite"`
	ContextUsed  int      `json:"contextUsed"`
	CostUSD      *float64 `json:"costUsd"`
	Source       string   `json:"source"`
}

// StatFromRun turns an ended round into its stat; ok is false for a round
// that is still open (it is sent once it ends).
func StatFromRun(d Delegation, run Run) (RunStat, bool) {
	if !run.Finished || !IsTerminal(run.Status) {
		return RunStat{}, false
	}
	st := RunStat{
		DelegationID:        d.ID,
		DelegationName:      cutRunes(d.Name, maxStatName),
		DelegationTitle:     NormalizeTitle(d.Title),
		Project:             cutRunes(d.Project, maxStatProject),
		Run:                 run.Number,
		Role:                run.Role,
		Status:              run.Status,
		Source:              "local",
		Session:             run.Session,
		Model:               cutRunes(run.Model, maxStatModel),
		ConfiguredModel:     cutRunes(run.ConfiguredModel, maxStatModel),
		ElapsedMs:           run.ElapsedMs,
		LimitMs:             run.LimitMs,
		FilesChangedCount:   run.FilesChangedCount,
		CommandsDeniedCount: run.CommandsDeniedCount,
	}
	if run.Source != nil {
		st.Source = "cloud"
	}
	if run.AuthKind != nil {
		st.AuthKind = cutRunes(*run.AuthKind, maxStatModel)
	}
	if run.StartedAt != nil {
		st.StartedAt = run.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	if run.EndedAt != nil {
		st.EndedAt = run.EndedAt.UTC().Format(time.RFC3339Nano)
	}
	if run.Verdict != nil {
		st.Verdict = *run.Verdict
	}
	st.Explore = run.Explore
	st.LoopSignalCount = len(run.LoopSignals)
	st.Readback = run.Readback
	st.EscalationCount = len(run.Escalations)
	for _, c := range run.Criteria {
		if c.Status == CriterionUnverifiable {
			st.UnverifiableCount++
		}
	}
	st.BriefRefusals = d.BriefRefusals
	st.QuotaPauses = len(run.QuotaPauses)
	if v := run.Verify; v != nil {
		// The API takes -1 (did not run to an exit) through 255.
		code := v.ExitCode
		if code < -1 || code > 255 {
			code = -1
		}
		st.VerifyExitCode = &code
	}
	if u := run.Usage; u != nil {
		src := u.Source
		if src == "" {
			// Records written before real counts were read carry estimates
			// (and an output count that was really context occupancy).
			src = "estimated"
		}
		st.Usage = &StatUsed{
			InputTokens:  u.InputTokens,
			OutputTokens: u.OutputTokens,
			CacheRead:    u.CacheRead,
			CacheWrite:   u.CacheCreation,
			ContextUsed:  u.ContextUsed,
			CostUSD:      u.CostUSD,
			Source:       src,
		}
	}
	return st, true
}

func cutRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}

// StatOfOpenRun is the stat of a round still under way: status "running",
// its start and the time so far, no end and no usage. The round's end
// replaces it (the API upserts, and does not turn an ended row back into a
// running one). ok is false for an ended round.
func StatOfOpenRun(d Delegation, run Run, now time.Time) (RunStat, bool) {
	if run.Finished || IsTerminal(run.Status) || run.StartedAt == nil {
		return RunStat{}, false
	}
	return RunStat{
		DelegationID:    d.ID,
		DelegationName:  cutRunes(d.Name, maxStatName),
		DelegationTitle: NormalizeTitle(d.Title),
		Project:         cutRunes(d.Project, maxStatProject),
		Run:             run.Number,
		Role:            run.Role,
		Status:          StatusRunning,
		Source:          map[bool]string{true: "cloud", false: "local"}[run.Source != nil],
		StartedAt:       run.StartedAt.UTC().Format(time.RFC3339Nano),
		ElapsedMs:       max(now.Sub(*run.StartedAt).Milliseconds(), 0),
		LimitMs:         run.LimitMs,
		Explore:         run.Explore,
		Readback:        run.Readback,
		BriefRefusals:   d.BriefRefusals,
		QuotaPauses:     len(run.QuotaPauses),
	}, true
}

// StatsReporter uploads the stats of ended rounds. The API upserts on
// (machine, delegation, run), so sending a round twice is harmless: every
// sync sends all ended rounds of the delegation, and a start of the bridge
// sends all of them — that is what makes a lost upload heal itself.
type StatsReporter struct {
	Store *Store
	Post  StatPoster
	// Ready, when set, must pass before the machine token leaves (the
	// server's identity is proved).
	Ready func() error

	mu sync.Mutex // one upload at a time
}

// StatsError is an upload the cloud did not take.
type StatsError struct {
	Status int
	Body   string
}

func (e *StatsError) Error() string {
	return fmt.Sprintf("stats upload answered HTTP %d", e.Status)
}

// Sync uploads the rounds of one delegation: the ended ones, then the one
// under way. The record is read under the upload lock, so of two syncs the
// later one sends the later state.
func (r *StatsReporter) Sync(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, err := r.Store.Load(id)
	if err != nil {
		return err
	}
	ended, open, err := r.statsOf(d)
	if err != nil {
		return err
	}
	return r.sendBoth(ended, open)
}

// sendBoth sends the ended rounds, then the open ones apart: a cloud from
// before running rows refuses the whole post, and that must not cost the
// ended rounds their upload. A refused open row is not an error.
func (r *StatsReporter) sendBoth(ended, open []RunStat) error {
	err := r.send(ended)
	_ = r.send(open) // the round's end or the next start sends it again
	return err
}

// Backfill uploads the ended rounds of every delegation on this machine.
func (r *StatsReporter) Backfill() error {
	// List stops at a record it cannot read; what it read before still goes.
	r.mu.Lock()
	defer r.mu.Unlock()
	list, err := r.Store.List()
	if err != nil && len(list) == 0 {
		return err
	}
	var ended, open []RunStat
	for _, d := range list {
		e, o, err := r.statsOf(d)
		if err != nil {
			continue
		}
		ended = append(ended, e...)
		open = append(open, o...)
	}
	return r.sendBoth(ended, open)
}

// projectOf names the project of a source repository; tests replace it.
var projectOf = workspace.ProjectName

// delegationProject is the project label of a delegation: the one recorded
// at init, or for a record made before projects were named, its source
// repository's.
func delegationProject(d Delegation) string {
	if d.Project != "" {
		return d.Project
	}
	if d.SourceRepo != "" {
		return projectOf(d.SourceRepo)
	}
	return ""
}

func (r *StatsReporter) statsOf(d Delegation) (ended, open []RunStat, err error) {
	// A record made before projects were named gets one from its source
	// repository; the record itself is left as it is.
	if d.Project == "" && d.SourceRepo != "" {
		d.Project = projectOf(d.SourceRepo)
	}
	runs, err := r.Store.Runs(d.ID)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	ended = make([]RunStat, 0, len(runs))
	for _, run := range runs {
		if st, ok := StatFromRun(d, run); ok {
			ended = append(ended, st)
		} else if st, ok := StatOfOpenRun(d, run, now); ok {
			open = append(open, st)
		}
	}
	return ended, open, nil
}

func (r *StatsReporter) send(stats []RunStat) error {
	if len(stats) == 0 {
		return nil
	}
	if r.Ready != nil {
		if err := r.Ready(); err != nil {
			return err
		}
	}
	// The caller holds r.mu: one upload at a time.
	for start := 0; start < len(stats); start += MaxRunStatsPerPost {
		end := min(start+MaxRunStatsPerPost, len(stats))
		body, status, err := r.Post.PostWithStatusTimeout(RunStatsPath,
			map[string]any{"runs": stats[start:end]}, StatsPostTimeout)
		if err != nil && status == 0 {
			return err
		}
		if status < 200 || status >= 300 {
			return &StatsError{Status: status, Body: cutRunes(string(body), 200)}
		}
	}
	return nil
}

// ExperimentReport is what `experiment-report --file` sends: the results of
// one evaluation run, as the experiment script wrote them.
type ExperimentReport struct {
	ExperimentID string            `json:"experimentId"`
	Label        string            `json:"label,omitempty"`
	Results      []json.RawMessage `json:"results"`
}

// MaxExperimentResults is the cap of one report; the API refuses more.
const MaxExperimentResults = 100
