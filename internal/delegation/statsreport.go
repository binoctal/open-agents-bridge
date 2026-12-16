package delegation

import (
	"encoding/json"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// The stats channel (ADR 0003, ADR 0016): the numbers and labels of rounds
// that ended — never a prompt, an answer or a command of its own — worked
// out on this machine and answered where the web asks from; the bridge no
// longer pushes them anywhere. A delegated session itself still has no
// outlet; this reads the round records the bridge already wrote. A round's
// problems are the one text that rides whole (v0.13.84): their one-line
// details are the status snapshot's own wording, so they travel at the same
// door and the same level — pulled on demand, never stored cloud-side (the
// api folds the answer and keeps nothing).

// ExperimentsPath is the device-token route experiment results go to (the
// `experiment-report` command, run by hand).
const ExperimentsPath = "/api/bridge/delegation-experiments"

// StatsPostTimeout bounds one experiment-report upload of the command line.
var StatsPostTimeout = 15 * time.Second

// MaxRunStatsPerPost caps the rows of one delegation:query answer — it
// capped one upload before ADR 0016. Past it the answer keeps the newest
// rows (by start time) and says so with truncated.
const MaxRunStatsPerPost = 200

// Caps of the free-text labels; the API enforces the same.
const (
	maxStatName    = 64
	maxStatModel   = 128
	maxStatProject = 128
)

// RunStat is one ended round as the stats channel carries it.
type RunStat struct {
	DelegationID        string    `json:"delegationId"`
	DelegationName      string    `json:"delegationName"`
	DelegationTitle     string    `json:"delegationTitle,omitempty"`
	DelegationGroup     string    `json:"delegationGroup,omitempty"`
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
	// Problems are what the round ran into (problems.go), whole — one line
	// each, the status snapshot's own wording (see the channel note above).
	Problems []Problem `json:"problems,omitempty"`
	// Only model labels and the change kind cross the stats channel.
	ModelChange *ModelChange `json:"modelChange,omitempty"`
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
		DelegationGroup:     NormalizeGroup(d.Group),
		Project:             cutRunes(d.Project, maxStatProject),
		Run:                 run.Number,
		Role:                run.Role,
		Status:              run.Status,
		Source:              "local",
		Session:             run.Session,
		Model:               cutRunes(run.Model, maxStatModel),
		ConfiguredModel:     cutRunes(run.ConfiguredModel, maxStatModel),
		ModelChange:         statModelChange(run.ModelChange),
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
	st.Problems = orEmptyProblems(run.Problems)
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
		DelegationGroup: NormalizeGroup(d.Group),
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

func statModelChange(change *ModelChange) *ModelChange {
	if change == nil {
		return nil
	}
	return &ModelChange{From: cutRunes(change.From, maxStatModel), To: cutRunes(change.To, maxStatModel), Latest: change.Latest}
}

// StatsReporter works out the stats of the rounds this machine ran. Nothing
// leaves the machine on its own (ADR 0016): the bridge answers a
// delegation:query with what this computes, and the caller decides what
// happens to the numbers.
type StatsReporter struct {
	Store *Store
}

// RunStatsSnapshot is the data of one stats ask: the rows of the rounds in
// the shape the old POST body had — {runs: [...]} — plus truncated when the
// cap dropped the oldest rows.
type RunStatsSnapshot struct {
	Runs      []RunStat `json:"runs"`
	Truncated bool      `json:"truncated,omitempty"`
}

// RunStats works out the stats of every delegation on this machine — the
// ended rounds and the ones under way — as the answer a delegation:query
// carries: the same rows the old uploads sent, asked for now instead of
// pushed. One answer holds at most MaxRunStatsPerPost rows, the newest by
// start time. A record that cannot be read is left out; the rest still go.
func (r *StatsReporter) RunStats() (*RunStatsSnapshot, error) {
	// List stops at a record it cannot read; what it read before still goes.
	list, err := r.Store.List()
	if err != nil && len(list) == 0 {
		return nil, err
	}
	var out []RunStat
	for _, d := range list {
		ended, open, err := r.statsOf(d)
		if err != nil {
			continue
		}
		out = append(out, ended...)
		out = append(out, open...)
	}
	if out == nil {
		out = []RunStat{} // "runs": [] clears; null would be a non-answer
	}
	if len(out) > MaxRunStatsPerPost {
		// The uploads went in batches; one WS answer cannot: keep the
		// newest rows and say that the oldest were dropped. The starts are
		// UTC RFC3339Nano, so their strings compare chronologically.
		sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt < out[j].StartedAt })
		out = out[len(out)-MaxRunStatsPerPost:]
		return &RunStatsSnapshot{Runs: out, Truncated: true}, nil
	}
	return &RunStatsSnapshot{Runs: out}, nil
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

// ExperimentReport is what `experiment-report --file` sends: the results of
// one evaluation run, as the experiment script wrote them.
type ExperimentReport struct {
	ExperimentID string            `json:"experimentId"`
	Label        string            `json:"label,omitempty"`
	Results      []json.RawMessage `json:"results"`
}

// MaxExperimentResults is the cap of one report; the API refuses more.
const MaxExperimentResults = 100
