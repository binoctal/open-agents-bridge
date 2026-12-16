package delegation

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The bridge side of `delegate decision add|list|retire`. add and retire are
// the only commands that write a source checkout in the delegation system;
// they write the registry alone and never commit it. list only reads.

type DecisionWriteResult struct {
	Command      string `json:"command"`
	Status       string `json:"status"`
	DelegationID string `json:"delegationId"`
	DecisionID   string `json:"decisionId,omitempty"`
	Registry     string `json:"registry,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

type DecisionListResult struct {
	Command      string              `json:"command"`
	Status       string              `json:"status"`
	DelegationID string              `json:"delegationId,omitempty"`
	Entries      []DecisionListEntry `json:"entries"`
	Text         string              `json:"text"`
	Reason       string              `json:"reason,omitempty"`
}

type DecisionListEntry struct {
	Repo           string     `json:"repo"`
	SourceRepo     string     `json:"sourceRepo"`
	ID             string     `json:"id"`
	Decision       string     `json:"decision"`
	Mode           string     `json:"mode"`
	Paths          []string   `json:"paths"`
	Guards         []string   `json:"guards"`
	Touches        int        `json:"touches"`
	LastTouched    string     `json:"lastTouched,omitempty"`
	Releases       int        `json:"releases"`
	Retired        bool       `json:"retired"`
	Stale          bool       `json:"stale,omitempty"`
	ReviewExpired  bool       `json:"reviewExpired,omitempty"`
	RetiredAt      *time.Time `json:"retiredAt,omitempty"`
	RetireUserSaid string     `json:"retireUserSaid,omitempty"`
}

func normalizeDecisionRel(rel string) string {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" {
		return ""
	}
	return pathpkg.Clean(rel)
}

func decisionRepoOf(d Delegation, rel string) (lockedRepoState, error) {
	repos := lockedReposOf(d)
	rel = normalizeDecisionRel(rel)
	if rel == "" || rel == "." {
		return repos[0], nil
	}
	for _, repo := range repos[1:] {
		if normalizeDecisionRel(repo.rel) == rel {
			return repo, nil
		}
	}
	var available []string
	for _, repo := range repos[1:] {
		available = append(available, repo.rel)
	}
	if len(available) == 0 {
		available = []string{"（无兄弟仓库或子模块）"}
	}
	return lockedRepoState{}, fmt.Errorf("委托 %s 没有 rel 为 %q 的仓库；可用：%s", d.ID, rel, strings.Join(available, "、"))
}

func parseDecisionAddRequest(req EntryRequest) (lockedDecisionAddInput, error) {
	paths, err := splitCommaList(req.Paths, "--paths")
	if err != nil {
		return lockedDecisionAddInput{}, err
	}
	guards, err := splitCommaList(req.Guards, "--guards")
	if err != nil {
		return lockedDecisionAddInput{}, err
	}
	pins, err := parseLockedPins(req.Pins)
	if err != nil {
		return lockedDecisionAddInput{}, err
	}
	input := lockedDecisionAddInput{
		Decision: strings.TrimSpace(req.Decision), Paths: paths, Guards: guards, Pins: pins,
		Mode: strings.TrimSpace(req.Mode), ReviewBy: strings.TrimSpace(req.ReviewBy), Source: strings.TrimSpace(req.Source),
	}
	if err := validateLockedDecisionAdd(input); err != nil {
		return lockedDecisionAddInput{}, err
	}
	return input, nil
}

func (e *Entry) decisionAdd(req EntryRequest, out replyWriter) {
	res := DecisionWriteResult{Command: CmdDecisionAdd, DelegationID: req.DelegationID, Status: "ok"}
	d, err := e.opt.Records.Load(req.DelegationID)
	if err == nil {
		var repo lockedRepoState
		repo, err = decisionRepoOf(d, req.Repo)
		if err == nil {
			var input lockedDecisionAddInput
			input, err = parseDecisionAddRequest(req)
			if err == nil {
				var written lockedWriteResult
				written, err = writeLockedDecisionAdd(e.opt.ConfigDir, d.ID, repo, input, time.Now())
				if err == nil {
					res.DecisionID, res.Registry, res.SHA256 = written.ID, written.Registry, written.AfterSHA256
					if looksLikeCommitHash(input.Source) {
						_ = out.event("source 是提交号，建议考虑 mode: block")
					}
				}
			}
		}
	}
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
	}
	_ = out.result(res)
	e.opt.Logf("委托 %s 登记定案（%s）", req.DelegationID, res.Status)
}

func (e *Entry) decisionRetire(req EntryRequest, out replyWriter) {
	res := DecisionWriteResult{Command: CmdDecisionRetire, DelegationID: req.DelegationID, Status: "ok"}
	d, err := e.opt.Records.Load(req.DelegationID)
	if err == nil {
		var repo lockedRepoState
		repo, err = decisionRepoOf(d, req.Repo)
		if err == nil {
			id := strings.TrimSpace(req.Decision)
			userSaid := strings.TrimSpace(req.Reason)
			var written lockedWriteResult
			written, err = writeLockedDecisionRetire(e.opt.ConfigDir, d.ID, repo, id, userSaid, time.Now())
			if err == nil {
				res.DecisionID, res.Registry, res.SHA256 = written.ID, written.Registry, written.AfterSHA256
			}
		}
	}
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
	}
	_ = out.result(res)
	e.opt.Logf("委托 %s retire 定案（%s）", req.DelegationID, res.Status)
}

func gitTopLevel(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("找不到当前目录")
	}
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s 不在 git 仓库里：%s", dir, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func sameDecisionPath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil {
		a = absA
	}
	if errB == nil {
		b = absB
	}
	if realA, err := filepath.EvalSymlinks(a); err == nil {
		a = realA
	}
	if realB, err := filepath.EvalSymlinks(b); err == nil {
		b = realB
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func touchHasRelPrefix(touch LockedTouch, rel string) bool {
	rel = normalizeDecisionRel(rel)
	if rel == "" || rel == "." {
		return false
	}
	prefix := strings.TrimSuffix(rel, "/") + "/"
	for _, file := range touch.Files {
		if strings.HasPrefix(filepath.ToSlash(file), prefix) {
			return true
		}
	}
	return false
}

func touchBelongsToRepo(d Delegation, rel string, touch LockedTouch) bool {
	rel = normalizeDecisionRel(rel)
	if len(touch.Files) == 0 {
		return rel == "" || rel == "."
	}
	if rel != "" && rel != "." {
		return touchHasRelPrefix(touch, rel)
	}
	for _, repo := range d.Repos {
		if touchHasRelPrefix(touch, repo.Rel) {
			return false
		}
	}
	return true
}

type lockedDecisionStatistics struct {
	touches     int
	lastTouched time.Time
	releases    int
}

func addLockedDecisionStatistics(store *Store, stats map[string]*lockedDecisionStatistics, d Delegation, rel string) {
	if store == nil {
		return
	}
	stat := func(id string) *lockedDecisionStatistics {
		if stats[id] == nil {
			stats[id] = &lockedDecisionStatistics{}
		}
		return stats[id]
	}
	for _, release := range d.LockReleases {
		stat(release.ID).releases++
	}
	runs, err := store.Runs(d.ID)
	if err != nil {
		return
	}
	for _, run := range runs {
		at := time.Time{}
		if run.EndedAt != nil {
			at = *run.EndedAt
		} else if run.StartedAt != nil {
			at = *run.StartedAt
		}
		seen := map[string]bool{}
		for _, touch := range run.LockedTouched {
			if seen[touch.ID] || !touchBelongsToRepo(d, rel, touch) {
				continue
			}
			seen[touch.ID] = true
			s := stat(touch.ID)
			s.touches++
			if at.After(s.lastTouched) {
				s.lastTouched = at
			}
		}
	}
}

func decisionStatisticsForDelegation(store *Store, d Delegation, rel string) map[string]*lockedDecisionStatistics {
	stats := map[string]*lockedDecisionStatistics{}
	addLockedDecisionStatistics(store, stats, d, rel)
	return stats
}

func decisionStatisticsForSource(store *Store, source string) map[string]*lockedDecisionStatistics {
	stats := map[string]*lockedDecisionStatistics{}
	if store == nil {
		return stats
	}
	all, err := store.List()
	if err != nil {
		return stats
	}
	for _, d := range all {
		rel := ""
		if sameDecisionPath(d.SourceRepo, source) {
			rel = "."
		} else {
			for _, repo := range d.Repos {
				if sameDecisionPath(repo.SourceRepo, source) {
					rel = repo.Rel
					break
				}
			}
		}
		if rel != "" {
			addLockedDecisionStatistics(store, stats, d, rel)
		}
	}
	return stats
}

func lockedEntryHasExistingFile(root string, d LockedDecision) bool {
	patterns := append(append([]string(nil), d.Paths...), d.Guards...)
	if len(patterns) == 0 {
		return false
	}
	found := false
	_ = filepath.WalkDir(root, func(path string, item fs.DirEntry, err error) error {
		if err != nil || found {
			return nil
		}
		if item.IsDir() {
			if item.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		if matchesAny(patterns, []string{filepath.ToSlash(rel)}) {
			found = true
		}
		return nil
	})
	return found
}

func latestRetireAudit(audits []lockedCommandAudit, source, id string) (time.Time, string, bool) {
	var latest time.Time
	userSaid := ""
	for _, audit := range audits {
		if audit.Command != CmdDecisionRetire || audit.DecisionID != id || !sameDecisionPath(audit.SourceRepo, source) {
			continue
		}
		// The audit file is append-only, so the last matching line is the
		// latest command even when two commands share one timestamp.
		latest, userSaid = audit.At, audit.UserSaid
	}
	return latest, userSaid, !latest.IsZero()
}

func overviewList(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	return strings.Join(values, ", ")
}

func renderDecisionList(groups map[string][]DecisionListEntry, order []string) string {
	var out strings.Builder
	wroteRepo := false
	for _, rel := range order {
		entries := groups[rel]
		if len(order) > 1 {
			if wroteRepo {
				out.WriteByte('\n')
			}
			fmt.Fprintf(&out, "仓库 %s\n", rel)
		}
		wroteRepo = true
		if len(entries) == 0 {
			out.WriteString("登记表没有条目\n")
			continue
		}
		for i, entry := range entries {
			if i > 0 {
				out.WriteByte('\n')
			}
			fmt.Fprintf(&out, "%s [%s] %s\n", entry.ID, entry.Mode, entry.Decision)
			fmt.Fprintf(&out, "  paths: %s；guards: %s\n", overviewList(entry.Paths), overviewList(entry.Guards))
			last := "-"
			if entry.LastTouched != "" {
				last = entry.LastTouched
			}
			fmt.Fprintf(&out, "  触及 %d 次；最近触及：%s；retired: %t\n", entry.Touches, last, entry.Retired)
			if entry.Mode == "warn" {
				fmt.Fprintf(&out, "  解除 %d 次\n", entry.Releases)
			}
			if entry.Stale {
				out.WriteString("  此条已失效\n")
			}
			if entry.ReviewExpired {
				out.WriteString("  请复核\n")
			}
			if entry.Retired && entry.RetiredAt != nil {
				fmt.Fprintf(&out, "  最近 retire：%s；原话：%s\n", timeForPerson(*entry.RetiredAt), entry.RetireUserSaid)
			}
		}
	}
	return out.String()
}

func decisionListEntry(repo lockedRepoState, d LockedDecision, stats map[string]*lockedDecisionStatistics, audits []lockedCommandAudit, today time.Time) DecisionListEntry {
	if d.Mode == "" {
		d.Mode = "warn"
	}
	entry := DecisionListEntry{
		Repo: repo.rel, SourceRepo: repo.source,
		ID: d.ID, Decision: d.Decision, Mode: d.Mode,
		Paths: append([]string(nil), d.Paths...), Guards: append([]string(nil), d.Guards...),
		Retired: d.Retired,
	}
	if stat := stats[d.ID]; stat != nil {
		entry.Touches, entry.Releases = stat.touches, stat.releases
		if !stat.lastTouched.IsZero() {
			entry.LastTouched = stat.lastTouched.Local().Format("2006-01-02")
		}
	}
	entry.Stale = !lockedEntryHasExistingFile(repo.source, d)
	if d.ReviewBy != "" {
		if review, err := time.ParseInLocation("2006-01-02", d.ReviewBy, time.Local); err == nil && review.Before(time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.Local)) {
			entry.ReviewExpired = true
		}
	}
	if d.Retired {
		if at, userSaid, ok := latestRetireAudit(audits, repo.source, d.ID); ok {
			atCopy := at
			entry.RetiredAt = &atCopy
			entry.RetireUserSaid = userSaid
		}
	}
	return entry
}

func (e *Entry) decisionList(req EntryRequest, out replyWriter) {
	res := DecisionListResult{Command: CmdDecisionList, DelegationID: req.DelegationID, Status: "ok", Entries: []DecisionListEntry{}}
	var repos []lockedRepoState
	var delegation *Delegation
	var err error
	if req.DelegationID != "" {
		var d Delegation
		d, err = e.opt.Records.Load(req.DelegationID)
		if err == nil {
			delegation = &d
			if req.Repo != "" {
				var repo lockedRepoState
				repo, err = decisionRepoOf(d, req.Repo)
				if err == nil {
					repos = []lockedRepoState{repo}
				}
			} else {
				repos = lockedReposOf(d)
			}
		}
	} else {
		if req.Repo != "" {
			err = errors.New("--repo 只能和 --id 一起用：rel 是相对一个委托的")
		} else {
			var root string
			root, err = gitTopLevel(req.Cwd)
			if err == nil {
				repos = []lockedRepoState{{rel: ".", source: root, repoKey: ""}}
			}
		}
	}
	var audits []lockedCommandAudit
	if err == nil {
		audits, err = lockedCommandAudits(e.opt.ConfigDir)
	}
	if err == nil {
		today := time.Now()
		groups := map[string][]DecisionListEntry{}
		var order []string
		for _, repo := range repos {
			readLockedRepo(&repo)
			switch {
			case repo.readErr != nil:
				err = repo.readErr
			case repo.loadErr != nil:
				err = repo.loadErr
			}
			if err != nil {
				break
			}
			var stats map[string]*lockedDecisionStatistics
			if delegation != nil {
				stats = decisionStatisticsForDelegation(e.opt.Records, *delegation, repo.rel)
			} else {
				stats = decisionStatisticsForSource(e.opt.Records, repo.source)
			}
			order = append(order, repo.rel)
			groups[repo.rel] = []DecisionListEntry{}
			for _, decision := range repo.reg.Decisions {
				entry := decisionListEntry(repo, decision, stats, audits, today)
				groups[repo.rel] = append(groups[repo.rel], entry)
				res.Entries = append(res.Entries, entry)
			}
		}
		if err == nil {
			sort.Strings(order)
			res.Text = renderDecisionList(groups, order)
		}
	}
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
	}
	_ = out.result(res)
}
