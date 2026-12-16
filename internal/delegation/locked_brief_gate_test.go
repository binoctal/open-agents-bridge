package delegation

import (
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// gateDelegation is a delegation whose source checkout holds the registry,
// for the brief gate's table cases.
func gateDelegation(t *testing.T, registry string) Delegation {
	t.Helper()
	repo := t.TempDir()
	if registry != "" {
		writeRegistryIn(t, repo, registry)
	}
	return Delegation{
		ID: "dl-gate", Workspace: repo, SourceRepo: repo, Branch: "b", BaseCommit: "base", RepoKey: "repo",
	}
}

const gateRegistry = `decisions:
  - id: D1
    decision: 核心文件不许推翻
    guards: ["src/core.guard"]
    paths: ["src/core.ts"]
    mode: block
  - id: DW
    decision: 只提醒的条目
    paths: ["src/watched.ts"]
    mode: warn
`

func briefWithFiles(filesSection, lockedCheck string) string {
	msg := "【用户原话】干活\n【完成标准】\nC1 做完——怎么验：看结果\n【改动文件】\n" + filesSection
	if lockedCheck != "" {
		msg += "\n【定案核对】\n" + lockedCheck
	}
	return msg
}

// C6: the brief gate, table-driven — block hits refuse without the section,
// reuse lines pass, change lines need a lock-release, warn hits only warn.
func TestLockedBriefGate(t *testing.T) {
	released := []LockRelease{{ID: "D1", UserSaid: "用户批准变更", At: time.Now()}}
	cases := []struct {
		name         string
		registry     string
		message      string
		releases     []LockRelease
		wantProblems int
		wantWarnings int
		problemHas   []string
	}{
		{
			name:         "block hit without the section refuses",
			registry:     gateRegistry,
			message:      briefWithFiles("src/core.ts", ""),
			wantProblems: 1,
			problemHas:   []string{"D1", "src/core.ts", "【定案核对】", "沿用 D1", "变更 D1"},
		},
		{
			name:     "block hit with a reuse line passes",
			registry: gateRegistry,
			message:  briefWithFiles("src/core.ts", "沿用 D1"),
		},
		{
			name:     "block hit with a reuse line in list form passes",
			registry: gateRegistry,
			message:  briefWithFiles("src/core.ts", "- 沿用 D1"),
		},
		{
			name:         "a reuse line with trailing prose does not count",
			registry:     gateRegistry,
			message:      briefWithFiles("src/core.ts", "沿用 D1 because the user said so"),
			wantProblems: 1,
			problemHas:   []string{"缺一行", "沿用 D1"},
		},
		{
			name:         "change line without a lock-release refuses",
			registry:     gateRegistry,
			message:      briefWithFiles("src/core.ts", "变更 D1"),
			wantProblems: 1,
			problemHas:   []string{"D1", "lock-release"},
		},
		{
			name:     "change line with a lock-release passes",
			registry: gateRegistry,
			message:  briefWithFiles("src/core.ts", "变更 D1"),
			releases: released,
		},
		{
			name:         "reuse and change lines together refuse",
			registry:     gateRegistry,
			message:      briefWithFiles("src/core.ts", "沿用 D1\n变更 D1"),
			releases:     released,
			wantProblems: 1,
			problemHas:   []string{"只能保留一行"},
		},
		{
			name:         "a hit id missing from the section refuses",
			registry:     gateRegistry,
			message:      briefWithFiles("src/core.ts", "沿用 D2"),
			wantProblems: 1,
			problemHas:   []string{"缺一行", "沿用 D1"},
		},
		{
			name:         "warn hit only warns",
			registry:     gateRegistry,
			message:      briefWithFiles("src/watched.ts", ""),
			wantWarnings: 1,
		},
		{
			name:     "no hit passes quietly",
			registry: gateRegistry,
			message:  briefWithFiles("src/other.ts", ""),
		},
		{
			name:         "absolute paths are excluded",
			registry:     gateRegistry,
			message:      briefWithFiles("/home/x/repo/src/core.ts", ""),
			wantProblems: 0,
		},
		{
			name:         "urls are excluded",
			registry:     gateRegistry,
			message:      briefWithFiles("https://x/src/core.ts", ""),
			wantProblems: 0,
		},
		{
			name:     "paths in criteria count as tokens",
			registry: gateRegistry,
			message:  "【用户原话】干活\n【完成标准】\nC1 改 src/core.ts 的逻辑——怎么验：看结果\n【定案核对】\n沿用 D1",
		},
		{
			name:     "no registry skips the gate",
			registry: "",
			message:  briefWithFiles("src/core.ts", ""),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := gateDelegation(t, tc.registry)
			d.LockReleases = tc.releases
			problems, warnings := checkLockedBriefGate(d, ParseBrief(tc.message))
			if len(problems) != tc.wantProblems {
				t.Fatalf("problems = %v, want %d", problems, tc.wantProblems)
			}
			if len(warnings) != tc.wantWarnings {
				t.Fatalf("warnings = %v, want %d", warnings, tc.wantWarnings)
			}
			for _, want := range tc.problemHas {
				joined := strings.Join(problems, "\n")
				if !strings.Contains(joined, want) {
					t.Errorf("problems lack %q:\n%s", want, joined)
				}
			}
			if tc.wantWarnings > 0 && !strings.Contains(warnings[0], "DW") {
				t.Errorf("warning lacks the id: %q", warnings[0])
			}
		})
	}
}

// Reviewer suggestion: the same decision id in two repositories is two hits,
// not one global id deduplicated across the project.
func TestLockedBriefGateDoesNotDeduplicateSameIDAcrossRepositories(t *testing.T) {
	d := gateDelegation(t, gateRegistry)
	other := t.TempDir()
	writeRegistryIn(t, other, gateRegistry)
	d.Repos = []workspace.RepoTree{{
		Kind: workspace.KindSibling, Rel: "../other", Path: other, Branch: "b", BaseCommit: "base", RepoKey: "other", SourceRepo: other,
	}}

	problems, _ := checkLockedBriefGate(d, ParseBrief(briefWithFiles("src/core.ts", "")))
	if len(problems) != 2 {
		t.Fatalf("problems = %v, want one per repository", problems)
	}
	joined := strings.Join(problems, "\n")
	for _, want := range []string{"D1（src/core.ts）", "D1（../other/src/core.ts）"} {
		if !strings.Contains(joined, want) {
			t.Errorf("problems lack %q:\n%s", want, joined)
		}
	}
}

// C6: the refusal rides the ordinary missing-section channel — a BriefError
// the command line prints with exit code 2.
func TestLockedBriefGateRefusesThroughTheBriefError(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, gateRegistry)
	be := r.refuse(RoleImplementer, briefWithFiles("src/core.ts", ""))
	joined := strings.Join(be.Problems, "\n")
	if !strings.Contains(joined, "D1") || !strings.Contains(joined, "【定案核对】") {
		t.Errorf("refusal problems:\n%s", joined)
	}
	if r.count(RoleImplementer) != 0 {
		t.Error("a refused brief started the implementer")
	}
}

// C6: reviewer and acceptor messages are not held to the gate, and neither
// are explore or readback rounds.
func TestLockedBriefGateOnlyJudgesImplementerRounds(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, gateRegistry)
	r.plan(RoleReviewer, script("review", "text 没有必改项"))

	// A reviewer round naming the governed path in its changed files starts.
	r.wait(r.submit(RoleReviewer, "【完成标准】\n"+rigCriterion+"\n【改动文件】\nsrc/core.ts"))
	// An explore round naming it starts too.
	r.plan(RoleImplementer, script("explore", "text 报告"))
	r.wait(r.submit(RoleImplementer, "摸一下 src/core.ts", func(req *Request) { req.Explore = true }))
}

// C6: a passing implementer brief carries the warn-entry warning into the
// round's notices.
func TestLockedBriefGateWarnReachesTheRoundNotices(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, gateRegistry)
	r.plan(RoleImplementer, script("干活", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, briefWithFiles("src/watched.ts", "")))
	assertStatus(t, res, StatusCompleted)
	joined := strings.Join(res.Notices, "\n")
	if !strings.Contains(joined, "warn 定案 DW") {
		t.Errorf("notices = %q", joined)
	}
}

// Reviewer suggestion: a warn hit is already visible in the acceptance of a
// detached round instead of appearing only when the long round ends.
func TestLockedBriefGateWarnReachesTheDetachedAcceptance(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, gateRegistry)
	er.plan(RoleImplementer, script("干活", "text 做完了"))

	req := request(CmdSend, "req-warn-detach", er.id)
	req.Role = RoleImplementer
	req.Message = briefWithFiles("src/watched.ts", "")
	req.Detach = true
	_, blob := dialEntry(t, er.entry).round(req)
	var acc RemoteAcceptance
	decode(t, blob, &acc)
	joined := strings.Join(acc.LockedBriefWarnings, "\n")
	if !strings.Contains(joined, "warn 定案 DW") {
		t.Errorf("acceptance warnings = %q", joined)
	}
}
