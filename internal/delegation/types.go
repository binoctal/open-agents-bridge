// Package delegation runs delegated sessions on this machine: the main
// session plans, other sessions implement, review and accept. The settings
// come from the cloud; everything a delegation produces — prompts, answers,
// events, records — stays on the device.
//
// The package knows no engine detail (see the engine package); everything
// that depends on one engine lives behind that interface.
package delegation

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// Roles. The commander is the main session the user talks to; the other three
// run as delegated sessions.
const (
	RoleCommander   = "commander"
	RoleImplementer = "implementer"
	RoleReviewer    = "reviewer"
	RoleAcceptor    = "acceptor"
)

// DelegatedRoles are the roles that run as delegated sessions.
var DelegatedRoles = []string{RoleImplementer, RoleReviewer, RoleAcceptor}

// IsDelegatedRole tells whether a role runs as a delegated session.
func IsDelegatedRole(role string) bool {
	return role == RoleImplementer || role == RoleReviewer || role == RoleAcceptor
}

// RoleName is what the event lines call a role.
func RoleName(role string) string {
	switch role {
	case RoleCommander:
		return "指挥者"
	case RoleImplementer:
		return "执行者"
	case RoleReviewer:
		return "评审者"
	case RoleAcceptor:
		return "验收者"
	}
	return role
}

// Kinds of identity a role can be bound to. The host login exists for the
// commander only: a delegated session never uses whoever is logged in on
// this machine.
const (
	IdentityHostLogin = "host-login"
	IdentityProfile   = "profile"
	// The two local config sources of a delegated Claude Code role (ADR 0005):
	// the project's own .claude settings, or this machine's global ~/.claude.
	// The credentials stay on the machine; the cloud only names the source.
	IdentityProject = "project"
	IdentityGlobal  = "global"
)

// IsLocalSource reports whether an identity kind reads its config from this
// machine (project or global) instead of a cloud profile.
func IsLocalSource(kind string) bool {
	return kind == IdentityProject || kind == IdentityGlobal
}

// Presets of the implementer permission. Reviewer and acceptor are always
// read-only.
const (
	PresetStandard = "standard"
	PresetReadonly = "readonly"
)

// Limits of the settings, the same the cloud enforces when they are saved.
const (
	MinTimeoutMinutes     = 5
	MaxTimeoutMinutes     = 120
	MaxRoleTimeoutMinutes = 180
	MaxModelLength        = 120
	MaxInstallCommand     = 500
	MaxTemplateLength     = 20000
	// QueueLimit is how many rounds of one lane (delegation) may wait for its running round.
	QueueLimit = 8
)

// ProbeTimeout is how long a first-use probe of a role may take. A variable
// so a test can shorten it.
var ProbeTimeout = 90 * time.Second

// HeartbeatAfter is the silence after which the event lines repeat the last
// event. A variable so a test can shorten it.
var HeartbeatAfter = 2 * time.Minute

// Limits of what a round keeps and reports. Anything longer is cut and
// marked; the full answer stays in the record file.
const (
	MaxFinalMessageChars = 6000
	MaxFilesChanged      = 200
	MaxDeniedCommands    = 50
	// MaxResultBytes keeps the result JSON inside the inline limit of a
	// main session's shell tool.
	MaxResultBytes = 20000
	// MaxModelsListed is how many models a readiness check lists per role.
	MaxModelsListed = 50
)

// Identity binds a role to who it acts as.
type Identity struct {
	Kind      string `json:"kind"`
	ProfileID string `json:"profileId,omitempty"`
	// Name is the profile's name when a local configuration file selects a
	// profile by name. It is never a credential and never replaces ProfileID
	// in what an old cloud sends.
	Name string `json:"name,omitempty"`
}

// RoleConfig is one row of the card: engine, identity, model and the role's
// own time limit. All four roles have the same shape.
type RoleConfig struct {
	Engine      string   `json:"engine"`
	Identity    Identity `json:"identity"`
	Model       string   `json:"model"`
	TrackLatest bool     `json:"trackLatest,omitempty"`
	// TimeoutMinutes is this role's own round limit; zero falls back to the
	// settings' single TimeoutMinutes.
	TimeoutMinutes int `json:"timeoutMinutes,omitempty"`
}

// Templates are the three prompts the cloud holds. Each must carry exactly
// one {{message}}.
type Templates struct {
	Task       string `json:"task"`
	Review     string `json:"review"`
	Acceptance string `json:"acceptance"`
}

// Settings is what the user saved on the card, shared by web, cloud and
// bridge. It never holds a credential: a profile is a number here.
type Settings struct {
	Roles                 map[string]RoleConfig `json:"roles"`
	TimeoutMinutes        int                   `json:"timeoutMinutes"`
	ImplementerPermission string                `json:"implementerPermission"`
	InstallCommand        string                `json:"installCommand"`
	Templates             Templates             `json:"templates"`
	// GateEnabled is the cloud's word on the delegate-or-self gate (ADR
	// 0011); nil — the cloud said nothing — means on. The bridge caches it
	// for the gate-check hook, which never waits on a network.
	GateEnabled *bool `json:"gateEnabled,omitempty"`
}

// GateOn tells whether the settings leave the gate on (the default).
func (s Settings) GateOn() bool { return s.GateEnabled == nil || *s.GateEnabled }

// Role returns one role's row; ok is false when the row is missing.
func (s Settings) Role(role string) (RoleConfig, bool) {
	r, ok := s.Roles[role]
	return r, ok
}

// Profile is one identity profile with its variables in plaintext. It exists
// in memory only: nothing may log it or write it to a record.
type Profile struct {
	ID   string            `json:"id"`
	Name string            `json:"name"`
	Env  map[string]string `json:"env"`
}

// Config is one pull of the cloud: the settings plus the plaintext variables
// of the profiles the roles selected.
type Config struct {
	Settings Settings           `json:"settings"`
	Profiles map[string]Profile `json:"profiles"`
	// NamedProfiles are plaintext profiles the cloud returned for profile
	// names a valid local configuration file asked about. Like Profiles, this
	// map is memory-only: it is never written to a round record.
	NamedProfiles map[string]Profile `json:"namedProfiles,omitempty"`
	// Source says whose cloud card this is: "project" (the project's own) or
	// "account". Empty from a cloud before per-project cards (ADR 0005). It
	// stays the cloud's wire field even when a local file takes over.
	Source string `json:"source,omitempty"`
	// ConfigSource is the effective source after local takeover: "local-file",
	// or the cloud card's "project"/"account" when no file is in effect.
	ConfigSource string `json:"configSource,omitempty"`
	// LocalFile is the absolute path of the file in effect; empty otherwise.
	LocalFile string `json:"localFile,omitempty"`
	// Project is the label the config was pulled for, when one was given.
	Project string `json:"project,omitempty"`
	// Repos are the sibling repositories added to the project by hand.
	Repos []string `json:"repos,omitempty"`
	// RepoInstallCommands are the install commands set for some of Repos, by
	// the path in Repos; a sibling without one gets the command its lock file
	// names (ADR 0005).
	RepoInstallCommands map[string]string `json:"repoInstallCommands,omitempty"`
}

// Statuses of a round.
const (
	StatusQueued      = "queued"
	StatusRunning     = "running"
	StatusCompleted   = "completed"
	StatusRefused     = "refused"
	StatusFailed      = "failed"
	StatusCancelled   = "cancelled"
	StatusTimedOut    = "timed_out"
	StatusStalled     = "stalled"
	StatusInterrupted = "interrupted"
	// StatusQuotaPaused: the engine's usage budget ran out; the round waits
	// for it to come back and goes on by itself (ADR 0008). Not an end.
	StatusQuotaPaused = "quota_paused"
)

// IsTerminal tells whether a round in this status is over.
func IsTerminal(status string) bool {
	switch status {
	case StatusCompleted, StatusRefused, StatusFailed, StatusCancelled, StatusTimedOut, StatusStalled, StatusInterrupted:
		return true
	}
	return false
}

// StatusName is what the event lines call a status.
func StatusName(status string) string {
	switch status {
	case StatusCompleted:
		return "完成"
	case StatusRefused:
		return "已拒绝"
	case StatusFailed:
		return "失败"
	case StatusCancelled:
		return "已取消"
	case StatusTimedOut:
		return "超时"
	case StatusStalled:
		return "卡死"
	case StatusInterrupted:
		return "中断"
	case StatusQueued:
		return "排队中"
	case StatusRunning:
		return "进行中"
	case StatusQuotaPaused:
		return "额度暂停"
	}
	return status
}

// DeniedCommand is a command the local policy refused.
type DeniedCommand struct {
	Command string `json:"command"`
	Reason  string `json:"reason"`
}

// SourceKindCloudSession marks a round whose command came in online: a cloud
// session steering this machine's delegations under a grant
// (add-delegation-online-steering). The local terminal needs no kind — a
// round commanded from it carries no Source at all.
const SourceKindCloudSession = "cloud-session"

// Source says where a round's command came from. A round commanded online
// carries the cloud session that sent it and the steering grant that
// authorized the session. Ids only: a source never holds anything a
// credential could be read from, so it survives every redaction and every
// hand-off unchanged, and a grant that was replaced does not rewrite the
// history of the rounds it authorized — the row keeps the ids it was run
// under.
type Source struct {
	Kind      string `json:"kind"`
	SessionID string `json:"sessionId"`
	GrantID   string `json:"grantId"`
}

// Usage is what a round consumed, as the engine reported it.
type Usage struct {
	InputTokens   int `json:"inputTokens"`
	OutputTokens  int `json:"outputTokens"`
	CacheCreation int `json:"cacheCreation"`
	CacheRead     int `json:"cacheRead"`
	ContextSize   int `json:"contextSize"`
	// ContextUsed is the occupied part of the context window when the round
	// ended (not work done).
	ContextUsed int `json:"contextUsed,omitempty"`
	// CostUSD is what the engine reported this round cost, when it did.
	CostUSD *float64 `json:"costUsd,omitempty"`
	// Source is "reported" (the engine's own counts) or "estimated"
	// (text-length estimate); empty in records written before 0.13.45.
	Source string `json:"source,omitempty"`
}

// Verdict values of an acceptance round.
const (
	VerdictPass    = "PASS"
	VerdictFail    = "FAIL"
	VerdictUnknown = "unknown"
)

// TitleMaxRunes is the longest title a delegation keeps; a longer one is cut.
const TitleMaxRunes = 40

// NormalizeTitle is a title as a delegation keeps it: one line, trimmed, at
// most TitleMaxRunes. A cut title ends in an ellipsis; when the cut would
// split an ASCII word, the word is left out unless doing so leaves too little
// of the title to read.
func NormalizeTitle(title string) string {
	one := strings.Join(strings.Fields(title), " ")
	runes := []rune(one)
	if len(runes) <= TitleMaxRunes {
		return one
	}
	end := TitleMaxRunes - 1
	if end > 0 && end < len(runes) && asciiWordRune(runes[end-1]) && asciiWordRune(runes[end]) {
		start := end - 1
		for start > 0 && asciiWordRune(runes[start-1]) {
			start--
		}
		if start >= 20 {
			end = start
		}
	}
	return string(runes[:end]) + "…"
}

func asciiWordRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// GroupMaxRunes is the longest group a delegation keeps; a longer one is cut.
const GroupMaxRunes = 20

// NormalizeGroup is a group as a delegation keeps it: one line, trimmed, at
// most GroupMaxRunes.
func NormalizeGroup(group string) string {
	return cutRunes(strings.Join(strings.Fields(group), " "), GroupMaxRunes)
}

// Schema is the layout version of the records on disk.
const Schema = 1

// LockRelease is one locked decision released for this delegation alone
// (ADR 0018): UserSaid is the person's words as the commander wrote them
// down, At when the release was recorded.
type LockRelease struct {
	ID       string    `json:"id"`
	UserSaid string    `json:"userSaid"`
	At       time.Time `json:"at"`
}

// Delegation is the record of one delegation: delegations/<id>/delegation.json.
type Delegation struct {
	Schema int    `json:"schema"`
	ID     string `json:"delegationId"`
	Name   string `json:"name"`
	// Title is what people read the delegation by (12-04): one line the
	// commander takes from its proposal, at most TitleMaxRunes; empty on
	// records made without one, which are read by Name.
	Title string `json:"title,omitempty"`
	// Group is the thing the delegation belongs to (12-11): one line of at
	// most GroupMaxRunes; empty on records made without one.
	Group      string `json:"group,omitempty"`
	RepoKey    string `json:"repoKey"`
	SourceRepo string `json:"sourceRepo"`
	// Project names the source repository on the stats channel
	// (workspace.ProjectName); empty on records made before it existed.
	Project    string `json:"project,omitempty"`
	Workspace  string `json:"workspace"`
	Branch     string `json:"branch"`
	BaseCommit string `json:"baseCommit"`
	// MaxRun is the number of the last round; round numbers only grow.
	MaxRun    int       `json:"maxRun"`
	CreatedAt time.Time `json:"createdAt"`
	// VerifyCommand runs in the workspace after every completed round of the
	// implementer that is not an explore round (ADR 0005). NoVerify records
	// that init was told there is none; records made before verify commands
	// have neither, and run none.
	VerifyCommand string `json:"verifyCommand,omitempty"`
	NoVerify      bool   `json:"noVerify,omitempty"`
	// Root holds every worktree of a project delegation with sibling
	// repositories (ADR 0005); empty when the workspace is the only root.
	Root string `json:"root,omitempty"`
	// Repos are the worktrees besides Workspace — submodules and siblings —
	// in the order they are merged back. Records made before projects have
	// none: they are a project of one repository.
	Repos []workspace.RepoTree `json:"repos,omitempty"`
	// Pinned is the card the delegation was made with (ADR 0004): its rounds
	// run with these members and templates whatever the delegation page says
	// later. Records made before pinning have none and read the card live.
	Pinned *PinnedCard `json:"pinned,omitempty"`
	// Unlocks are the releases of the rework gate, oldest first; only a
	// person on the web makes one (gate.go).
	Unlocks []Unlock `json:"unlocks,omitempty"`
	// LockReleases are the locked decisions released for this delegation
	// alone (ADR 0018), newest entries appended; releasing the same id again
	// replaces its earlier entry.
	LockReleases []LockRelease `json:"lockReleases,omitempty"`
	// ArchivedAt is when the delegation was archived (ADR 0006): its
	// worktrees are gone, its branches and records stay, and it takes no
	// more rounds.
	ArchivedAt *time.Time `json:"archivedAt,omitempty"`
	// MergedAt is when `merge` last committed the delegation's changes;
	// rounds that ended before it no longer wait for a person (ADR 0009).
	MergedAt *time.Time `json:"mergedAt,omitempty"`
	// MergedLocked is the locked-decision touch snapshot taken by the last
	// successful `merge` (ADR 0018). Nil means the record has no snapshot;
	// a non-nil snapshot with no touches means the merge touched none.
	MergedLocked *MergedLockedSnapshot `json:"mergedLocked,omitempty"`
	// MergedTips are the delegation-branch tips resolved for the no-snapshot
	// post-merge recomputation, keyed by repository key (falling back to the
	// repository's relative place). They let that recomputation survive the
	// branch being deleted after a manual merge. Nil means none was recorded.
	MergedTips map[string]string `json:"mergedTips,omitempty"`
	// Readback says the first implementation round must follow a readback
	// the commander confirmed (init --readback, ADR 0007).
	Readback bool `json:"readback,omitempty"`
	// Criteria are the criteria frozen when the first implementation round
	// was taken, as the latest message that carried them wrote them; empty
	// until then (ADR 0007).
	Criteria []BriefCriterion `json:"criteria,omitempty"`
	// BriefRefusals counts the messages the brief check refused.
	BriefRefusals int `json:"briefRefusals,omitempty"`
	// CommanderSessions are the commander sessions that commanded this
	// delegation, deduplicated, oldest first (ADR 0011): the entry takes them
	// from the request's session id at init/send/start/merge/archive. The
	// spans report reads the commanders' transcripts by them, and the
	// gate-check hook lets a session that made a delegation edit its
	// repository. Records made before the field have none and read as they
	// always did.
	CommanderSessions []string `json:"commanderSessions,omitempty"`
}

// PinnedCard is the card the delegation last ran with: init's, then each
// round's. Every round runs on the delegation page's card as it is now (hot
// reload, ADR 0004 revision 2026-12-05); the record only lets the round say
// what changed since the last one. It holds no credential.
type PinnedCard struct {
	Settings Settings `json:"settings"`
	// Source is the config's Source when recorded: "project" or "account".
	Source   string    `json:"source,omitempty"`
	PinnedAt time.Time `json:"pinnedAt"`
}

// EffectiveConfigSource is the canonical source of a config. ConfigSource is
// the field new code writes; Source alone is what a cloud answer or an old
// test fixture may carry.
func EffectiveConfigSource(cfg *Config) string {
	if cfg == nil {
		return ""
	}
	if cfg.ConfigSource != "" {
		return cfg.ConfigSource
	}
	return cfg.Source
}

// PinCard records the card of a config as the one the delegation runs with.
func PinCard(cfg *Config, now time.Time) *PinnedCard {
	return &PinnedCard{Settings: cfg.Settings, Source: EffectiveConfigSource(cfg), PinnedAt: now}
}

// CardChanges lists, one line each, what of the card differs from the one the
// delegation last ran with: the members' engine, identity and model, the
// time limit, the implementer's permission and the templates. The install
// command and the gate are left out: no round runs on them. Nil when
// nothing changed, or when there is no earlier card to compare with.
func CardChanges(last *PinnedCard, cfg *Config) []string {
	if last == nil {
		return nil
	}
	var out []string
	currentSource := EffectiveConfigSource(cfg)
	if last.Source != currentSource && last.Source != "" {
		if last.Source == "local-file" || currentSource == "local-file" {
			out = append(out, "配置来源："+configSourceName(last.Source)+" → "+configSourceName(currentSource))
		} else {
			out = append(out, "成员配置的来源："+cardSourceName(last.Source)+" → "+cardSourceName(currentSource))
		}
	}
	old, cur := last.Settings, cfg.Settings
	for _, role := range DelegatedRoles {
		a, _ := old.Role(role)
		b, _ := cur.Role(role)
		name := RoleName(role)
		if a.Engine != b.Engine {
			out = append(out, name+"的引擎："+orDash(a.Engine)+" → "+orDash(b.Engine))
		}
		if a.Identity != b.Identity {
			out = append(out, name+"的身份："+identityName(a.Identity)+" → "+identityName(b.Identity))
		}
		if a.Model != b.Model {
			out = append(out, name+"的模型："+orDash(a.Model)+" → "+orDash(b.Model))
		}
		if a.TrackLatest != b.TrackLatest {
			out = append(out, name+"的跟最新设置改了")
		}
		if a.TimeoutMinutes != b.TimeoutMinutes {
			out = append(out, fmt.Sprintf("%s单轮时限：%s → %s", name, roleTimeoutText(a.TimeoutMinutes), roleTimeoutText(b.TimeoutMinutes)))
		}
	}
	if old.TimeoutMinutes != cur.TimeoutMinutes {
		out = append(out, fmt.Sprintf("单轮时限：%d 分钟 → %d 分钟", old.TimeoutMinutes, cur.TimeoutMinutes))
	}
	if old.ImplementerPermission != cur.ImplementerPermission {
		out = append(out, "执行者权限："+orDash(old.ImplementerPermission)+" → "+orDash(cur.ImplementerPermission))
	}
	if old.Templates.Task != cur.Templates.Task {
		out = append(out, "任务模板改了")
	}
	if old.Templates.Review != cur.Templates.Review {
		out = append(out, "评审模板改了")
	}
	if old.Templates.Acceptance != cur.Templates.Acceptance {
		out = append(out, "验收模板改了")
	}
	return out
}

func roleTimeoutText(minutes int) string {
	if minutes == 0 {
		return "未设"
	}
	return fmt.Sprintf("%d 分钟", minutes)
}

func cardSourceName(source string) string {
	if source == "project" {
		return "项目自己的"
	}
	return "账号默认"
}

func configSourceName(source string) string {
	switch source {
	case "local-file":
		return "本地文件"
	case "project":
		return "项目卡"
	default:
		return "账号卡"
	}
}

func identityName(id Identity) string {
	if id.Name != "" {
		return id.Kind + " " + id.Name
	}
	if id.ProfileID != "" {
		return id.Kind + " " + id.ProfileID
	}
	return orDash(id.Kind)
}

func orDash(s string) string {
	if s == "" {
		return "（空）"
	}
	return s
}

// MainRepo is the main worktree as one of the project's repositories.
func (d Delegation) MainRepo() workspace.RepoTree {
	return workspace.RepoTree{Kind: workspace.KindMain, Name: d.Project, Rel: ".", Path: d.Workspace, Branch: d.Branch,
		BaseCommit: d.BaseCommit, RepoKey: d.RepoKey, SourceRepo: d.SourceRepo}
}

// AllRepos lists the main worktree first, then the others.
func (d Delegation) AllRepos() []workspace.RepoTree {
	return append([]workspace.RepoTree{d.MainRepo()}, d.Repos...)
}

// MergeOrder is the order the repositories are merged back in: submodules
// deepest first, then siblings, then the main repository.
func (d Delegation) MergeOrder() []workspace.RepoTree {
	return append(append([]workspace.RepoTree{}, d.Repos...), d.MainRepo())
}

// Scope is where the rounds of the delegation may write: below the root,
// relative to the main worktree, with every worktree's own .git and engine
// settings kept.
func (d Delegation) Scope() policy.Scope {
	if d.Root == "" && len(d.Repos) == 0 {
		return policy.Scope{Root: d.Workspace}
	}
	root := d.Root
	if root == "" {
		root = d.Workspace
	}
	repos := []string{d.Workspace}
	for _, r := range d.Repos {
		repos = append(repos, r.Path)
	}
	return policy.Scope{Root: root, Cwd: d.Workspace, Repos: repos}
}

// ChangedFiles lists what changed in every worktree of the delegation,
// relative to the main worktree.
func (d Delegation) ChangedFiles() ([]string, error) {
	if len(d.Repos) == 0 {
		return workspace.ChangedFiles(d.Workspace)
	}
	return workspace.ProjectChangedFiles(d.Workspace, d.Repos)
}

// TestTouch is a test file the delegation touched (workspace.TestChange).
type TestTouch = workspace.TestChange

// LockedTouch is the evidence that one active locked decision was touched in
// an implementer round (ADR 0018). Files are relative to the delegation's
// main worktree. Unlocked marks a decision released for this delegation;
// Indirect marks evidence that came through a guard's snapshot, package
// manifest or test configuration rather than the guard file itself.
type LockedTouch struct {
	ID       string   `json:"id"`
	Decision string   `json:"decision"`
	Files    []string `json:"files"`
	Mode     string   `json:"mode"`
	Unlocked bool     `json:"unlocked"`
	Indirect bool     `json:"indirect"`
}

// ResultDetails is the collapsible evidence layer of a result. The third
// batch keeps only overturns here; assertion excerpts stay inside their own
// testsTouched entry as the single source of truth (ADR 0018).
type ResultDetails struct {
	Overturns workspace.OverturnsEvidence `json:"overturns"`
}

// MergedLockedSnapshot is what a successful merge knew about the locked
// decisions the delegation branch touched at that point (ADR 0018). The
// separate structure lets a record tell "no snapshot was written" apart from
// "the merge was checked and touched nothing".
type MergedLockedSnapshot struct {
	Touches []LockedTouch `json:"touches"`
}

// TestChanges lists the test files of every worktree that differ from the
// delegation's base commits.
func (d Delegation) TestChanges() ([]TestTouch, error) {
	out, _, err := workspace.ProjectTestChangesWithNote(d.Workspace, d.BaseCommit, d.Repos)
	return out, err
}

// TestChangesWithNote is TestChanges with the evidence note that says when
// a repository's diff was cut at its byte cap.
func (d Delegation) TestChangesWithNote() ([]TestTouch, string, error) {
	return workspace.ProjectTestChangesWithNote(d.Workspace, d.BaseCommit, d.Repos)
}

// Fingerprint sums up every worktree of the delegation.
func (d Delegation) Fingerprint() (string, error) {
	if len(d.Repos) == 0 {
		return workspace.Fingerprint(d.Workspace)
	}
	return workspace.ProjectFingerprint(d.Workspace, d.Repos)
}

// CheckWorkspace checks every worktree of the delegation.
func (d Delegation) CheckWorkspace() error {
	t := workspace.Tree{Path: d.Workspace, SourceRepo: d.SourceRepo}
	if err := workspace.Check(&t); err != nil {
		return err
	}
	return workspace.CheckRepos(d.Repos)
}

// Run is the record of one round: delegations/<id>/runs/<n>-<role>.json.
// Paths in FilesChanged are relative to the workspace; FilesChangedAbsolute
// holds the complete paths. No environment value is ever written here.
type Run struct {
	Schema       int    `json:"schema"`
	DelegationID string `json:"delegationId"`
	Number       int    `json:"run"`
	Role         string `json:"role"`
	Status       string `json:"status"`
	// RequestID is the id the caller minted; a retry with the same id gets
	// this round's result instead of a second run.
	RequestID string `json:"requestId,omitempty"`
	// Source is set when the command came in online; a local round keeps it
	// nil. It is a receipt only: nothing later reads it back to decide.
	Source *Source `json:"source,omitempty"`
	// Explore marks an explore round of the implementer: read-only, on a
	// session of its own.
	Explore bool `json:"explore,omitempty"`
	// Readback marks a readback round of the implementer: it reads the code
	// and says what it understood, on its usual session (ADR 0007).
	Readback bool `json:"readback,omitempty"`
	// Verify is the verify command's run after the round, when there was one.
	Verify *VerifyResult `json:"verify,omitempty"`
	// Session is "fresh" or "continued" once a session was taken.
	Session         string `json:"session,omitempty"`
	Model           string `json:"model,omitempty"`
	ConfiguredModel string `json:"configuredModel,omitempty"`
	// ConfigSource is the effective configuration source of this round:
	// "local-file", "project" or "account".
	ConfigSource string `json:"configSource,omitempty"`
	// Engine is the engine of the role's card row this round ran with.
	Engine string `json:"engine,omitempty"`
	// IdentitySource is where the role's configuration came from: project,
	// global, or profile:<name> (profile:<id> when the name is missing). It
	// never carries a credential, an environment value or a local path.
	IdentitySource string `json:"identitySource,omitempty"`
	// AuthKind is the identity the session reported for itself; null when it
	// reported none. It is kept as a receipt, never used to refuse.
	AuthKind              *string         `json:"authKind"`
	StartedAt             *time.Time      `json:"startedAt,omitempty"`
	EndedAt               *time.Time      `json:"endedAt,omitempty"`
	ElapsedMs             int64           `json:"elapsedMs"`
	LimitMs               int64           `json:"limitMs"`
	GraceCount            int             `json:"graceCount,omitempty"`
	GraceMs               int64           `json:"graceMs,omitempty"`
	FinalMessage          string          `json:"finalMessage"`
	FinalMessageLen       int             `json:"finalMessageLength"`
	FilesChanged          []string        `json:"filesChanged"`
	FilesChangedAbsolute  []string        `json:"filesChangedAbsolute"`
	FilesChangedTruncated bool            `json:"filesChangedTruncated"`
	CommandsDenied        []DeniedCommand `json:"commandsDenied"`
	// FilesChangedCount and CommandsDeniedCount are the true numbers behind
	// the two lists, which are cut at their caps.
	FilesChangedCount   int    `json:"filesChangedCount"`
	CommandsDeniedCount int    `json:"commandsDeniedCount"`
	Usage               *Usage `json:"usage,omitempty"`
	// Notices: see Result.
	Notices []string `json:"notices,omitempty"`
	Verdict *string  `json:"verdict,omitempty"`
	// Criteria are the acceptor's judgments of each criterion, read from the
	// json block of its answer; VerdictNote says when they changed or made
	// the verdict (AcceptanceOf).
	Criteria    []Criterion `json:"criteria,omitempty"`
	VerdictNote string      `json:"verdictNote,omitempty"`
	// Escalations, EscalationNote, Suggestions, TestsTouched, LockedTouched,
	// Details and LockedMergedWarning: see Result.
	Escalations         []Escalation   `json:"escalations,omitempty"`
	EscalationNote      string         `json:"escalationNote,omitempty"`
	Suggestions         []Suggestion   `json:"suggestions,omitempty"`
	TestsTouched        []TestTouch    `json:"testsTouched,omitempty"`
	LockedTouched       []LockedTouch  `json:"lockedTouched,omitempty"`
	Details             *ResultDetails `json:"details,omitempty"`
	LockedMergedWarning string         `json:"lockedMergedWarning,omitempty"`
	// LoopSignals: see Result.
	LoopSignals []LoopSignal `json:"loopSignals,omitempty"`
	// CardChanged: see Result.
	CardChanged []string     `json:"cardChanged,omitempty"`
	ModelChange *ModelChange `json:"modelChange,omitempty"`
	// QuotaPauses are the times the round waited for the engine's usage
	// budget (ADR 0008); PausedMs is how long it waited in all, which does
	// not count toward its time limit. ResumeAt is set while it waits.
	QuotaPauses []QuotaPause `json:"quotaPauses,omitempty"`
	PausedMs    int64        `json:"pausedMs,omitempty"`
	ResumeAt    *time.Time   `json:"resumeAt,omitempty"`
	// Reason says why the round ended in a status other than completed.
	Reason string `json:"reason,omitempty"`
	// Problems: see Result.
	Problems []Problem `json:"problems,omitempty"`
	// Finished is the "over" mark: nothing that arrives later is recorded.
	Finished bool `json:"finished"`
}

// Result is the compact JSON a command prints as its last stdout line.
type Result struct {
	DelegationID          string          `json:"delegationId"`
	Run                   int             `json:"run"`
	Role                  string          `json:"role"`
	Status                string          `json:"status"`
	Model                 *string         `json:"model"`
	AuthKind              *string         `json:"authKind"`
	Session               string          `json:"session"`
	FinalMessage          string          `json:"finalMessage"`
	FinalMessageTruncated bool            `json:"finalMessageTruncated"`
	FilesChanged          []string        `json:"filesChanged"`
	FilesChangedCount     int             `json:"filesChangedCount"`
	FilesChangedTruncated bool            `json:"filesChangedTruncated"`
	CommandsDenied        []DeniedCommand `json:"commandsDenied"`
	// CommandsDeniedCount is the true number behind the list, which is cut
	// at its cap.
	CommandsDeniedCount     int  `json:"commandsDeniedCount"`
	CommandsDeniedTruncated bool `json:"commandsDeniedTruncated"`
	// Source is set when the round was commanded online (cloud session +
	// steering grant); the remote caller and the web both read it to label
	// the round's origin.
	Source *Source `json:"source,omitempty"`
	// Explore marks an explore round: its answer is a report, and it
	// changed no file.
	Explore bool `json:"explore,omitempty"`
	// Readback marks a readback round: its answer is what the implementer
	// understood, its plan and its questions (in Escalations).
	Readback bool `json:"readback,omitempty"`
	// ConfigSource is the effective configuration source of this round:
	// "local-file", "project" or "account".
	ConfigSource string `json:"configSource,omitempty"`
	// Verify is the delegation's verify command as the bridge ran it after
	// the round: objective evidence for the acceptor and the commander. Its
	// failure does not change Status; the round did what it did.
	Verify *VerifyResult `json:"verify,omitempty"`
	Usage  *Usage        `json:"usage"`
	// Notices are advisory lines attached to the round; they never change
	// its state (a large implementer brief is one).
	Notices []string `json:"notices,omitempty"`
	Verdict *string  `json:"verdict"`
	// Criteria and VerdictNote: the acceptor's judgment of each criterion
	// and what corrected the verdict, when its answer listed them.
	Criteria    []Criterion `json:"criteria,omitempty"`
	VerdictNote string      `json:"verdictNote,omitempty"`
	// Escalations are the questions an implementer, readback or explore round
	// handed to the commander instead of guessing; such a round does not count
	// as a failed check. EscalationNote says when some of them were dropped by
	// the round's cap.
	Escalations    []Escalation `json:"escalations,omitempty"`
	EscalationNote string       `json:"escalationNote,omitempty"`
	// Suggestions are a reviewer's non-binding improvement notes, read from
	// the json block of its answer. They are recorded only, never injected
	// into a later round.
	Suggestions []Suggestion `json:"suggestions,omitempty"`
	// TestsTouched lists test files the delegation changed, deleted or
	// weakened against its base commit (implementer rounds only).
	TestsTouched []TestTouch `json:"testsTouched,omitempty"`
	// LockedTouched lists the active locked decisions whose paths, guards,
	// indirect guards or pinned literals the round touched (ADR 0018).
	LockedTouched []LockedTouch `json:"lockedTouched,omitempty"`
	// Details is collapsible evidence that is not part of Problems. At this
	// stage it carries only overturns, including a timeout or failure note.
	Details *ResultDetails `json:"details,omitempty"`
	// LockedMergedWarning repeats the post-merge locked-decision warning
	// when this delegation was accepted for another round (ADR 0018).
	LockedMergedWarning string `json:"lockedMergedWarning,omitempty"`
	// LoopSignals are the patterns of the round that looked like going in
	// circles (loopsignals.go). Whether one also ends the round follows the
	// LoopCancel and explore-round rules there.
	LoopSignals []LoopSignal `json:"loopSignals,omitempty"`
	// CardChanged lists what of the delegation page's card changed since the
	// delegation's last round; this round already ran on the new card (hot
	// reload). The commander relays it to the user.
	CardChanged []string     `json:"cardChanged,omitempty"`
	ModelChange *ModelChange `json:"modelChange,omitempty"`
	// Gate is set when the rework gate held the round (StatusNeedsHuman).
	Gate *Gate `json:"gate,omitempty"`
	// QuotaPauses counts the round's waits for the usage budget. ResetAt
	// and ResumeAt are set on a quota_paused result: when the engine said
	// its budget comes back, and when the bridge goes on (ADR 0008).
	QuotaPauses int        `json:"quotaPauses,omitempty"`
	ResetAt     *time.Time `json:"resetAt,omitempty"`
	ResumeAt    *time.Time `json:"resumeAt,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	// Problems is everything the round ran into that the user hears about:
	// waits, refusals, failures of the machine or the engine (problems.go).
	// Empty, not null, when there was none.
	Problems  []Problem `json:"problems"`
	Record    string    `json:"record"`
	ElapsedMs int64     `json:"elapsedMs"`
}

// QuotaPause is one wait of a round for the engine's usage budget.
type QuotaPause struct {
	At       time.Time `json:"at"`
	ResetAt  time.Time `json:"resetAt"`
	ResumeAt time.Time `json:"resumeAt"`
	// ResumedAt is when the round went on; nil while it waits, or when it
	// never did (cancelled, the bridge stopped).
	ResumedAt *time.Time `json:"resumedAt,omitempty"`
	// Known tells whether ResetAt is the engine's own time.
	Known bool `json:"known"`
}

// VerifyResult is one run of a delegation's verify command. ExitCode is -1
// when it did not run to an exit (refused, timed out, cancelled); Problem then
// says why. Output is the tail of what it printed.
type VerifyResult struct {
	Command   string `json:"command"`
	ExitCode  int    `json:"exitCode"`
	Output    string `json:"output"`
	ElapsedMs int64  `json:"elapsedMs"`
	Problem   string `json:"problem,omitempty"`
	// Environment is set when the failure looks like the machine's, not the
	// code's (envfail.go): the line of output that carries the sign, or the
	// note of an exit code that says one. Such a round counts toward neither
	// side of the rework gate. Records written before the field read as code
	// failures, the way they always did.
	Environment string `json:"environment,omitempty"`
	// Outcome says which of these it was, so that a reader never takes a
	// command the rules refused, which never ran, for a failing test, or
	// for a pass: one of the Verify* outcomes. Empty in records made before
	// the field; VerifyOutcomeOf reads those.
	Outcome string `json:"outcome,omitempty"`
	// PathNote says which source-repository paths of the command were written
	// the way they are found from the workspace before it ran.
	PathNote string `json:"pathNote,omitempty"`
}

// The outcomes of a verify run.
const (
	// VerifyPassed: it ran and exited 0.
	VerifyPassed = "passed"
	// VerifyFailed: it ran and exited non-zero; the code's failure.
	VerifyFailed = "failed"
	// VerifyEnvironment: it ran and failed for the machine, not the code.
	VerifyEnvironment = "environment"
	// VerifyRefused: the rules of a delegated terminal refused it; it never
	// ran. Not a test result, and not a pass.
	VerifyRefused = "refused"
	// VerifyUnfinished: it started, or was to start, and did not run to an
	// exit: timed out, or the round was stopped.
	VerifyUnfinished = "unfinished"
)

// VerifyOutcomeOf is the outcome of a verify run, records from before the
// field included.
func VerifyOutcomeOf(v VerifyResult) string {
	switch {
	case v.Outcome != "":
		return v.Outcome
	case v.Problem != "" && strings.Contains(v.Problem, "命令规则"):
		return VerifyRefused
	case v.Problem != "":
		return VerifyUnfinished
	case v.ExitCode == 0:
		return VerifyPassed
	case v.Environment != "":
		return VerifyEnvironment
	}
	return VerifyFailed
}

var idPattern = regexp.MustCompile(`^dl-[a-z0-9]{6}$`)

// ValidID tells whether s is a well-formed delegation id. Ids arrive from the
// command line and become path components, so nothing else is accepted.
func ValidID(s string) bool { return idPattern.MatchString(s) }
