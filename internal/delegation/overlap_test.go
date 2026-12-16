package delegation

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// overlapFixture makes two delegations of the rig's repository whose latest
// rounds are running, with the given files in their complete recorded lists.
func overlapFixture(t *testing.T, er *entryRig, firstFiles, secondFiles []string) (Delegation, Delegation) {
	t.Helper()
	first, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	first.Title = "第一个"
	first.CreatedAt = time.Now().Add(-time.Minute)
	if err := er.store.Save(first); err != nil {
		t.Fatal(err)
	}
	secondID := er.delegation("overlap-second")
	second, err := er.store.Load(secondID)
	if err != nil {
		t.Fatal(err)
	}
	second.Title = "第二个"
	second.CreatedAt = time.Now()
	if err := er.store.Save(second); err != nil {
		t.Fatal(err)
	}
	saveOverlapRun(t, er, first, 1, StatusRunning, firstFiles)
	saveOverlapRun(t, er, second, 1, StatusRunning, secondFiles)
	return first, second
}

// saveOverlapRun writes one round whose complete absolute file list is files,
// while the relative list is cut the way a round result is. The overlap code
// must read the absolute, complete one.
func saveOverlapRun(t *testing.T, er *entryRig, d Delegation, number int, status string, files []string) {
	t.Helper()
	run := testRun(d.ID, number, RoleImplementer, status)
	absolute := make([]string, 0, len(files))
	for _, file := range files {
		absolute = append(absolute, filepath.Join(d.Workspace, filepath.FromSlash(file)))
	}
	run.FilesChangedAbsolute = absolute
	run.FilesChangedCount = len(files)
	run.FilesChanged = append([]string(nil), files...)
	if len(files) > MaxFilesChanged {
		run.FilesChanged = append([]string(nil), files[:MaxFilesChanged]...)
		run.FilesChangedTruncated = true
	}
	if err := er.store.SaveRun(run); err != nil {
		t.Fatal(err)
	}
}

func overlapTextAssertions(text string, first, second Delegation, files string) bool {
	return strings.Contains(text, "改动交集：") &&
		strings.Contains(text, first.ID+"「"+first.Title+"」") &&
		strings.Contains(text, second.ID+"「"+second.Title+"」") &&
		strings.Contains(text, files)
}

func TestOverlapShownInListAndStatus(t *testing.T) {
	er := newEntryRig(t)
	first, second := overlapFixture(t, er,
		[]string{"src/a.go", "src/b.go", "src/only-first.go"},
		[]string{"src/a.go", "src/b.go", "src/only-second.go"})

	cc := newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdList}); err != nil {
		t.Fatalf("list: %v (%s)", err, cc.errs.String())
	}
	if !overlapTextAssertions(cc.out.String(), first, second, "src/a.go、src/b.go") {
		t.Fatalf("list output lacks the overlap line:\n%s", cc.out.String())
	}
	if strings.Contains(cc.out.String(), "src/only-first.go") || strings.Contains(cc.out.String(), "src/only-second.go") {
		t.Fatalf("the overlap line lists files outside the intersection:\n%s", cc.out.String())
	}
	if got := strings.Count(cc.out.String(), "改动交集："); got != 1 {
		t.Fatalf("list output has %d overlap lines, want 1:\n%s", got, cc.out.String())
	}

	listed := askList(t, er, er.repo, false)
	if len(listed.ChangeOverlaps) != 1 {
		t.Fatalf("list json overlaps = %+v", listed.ChangeOverlaps)
	}
	if got := strings.Join(listed.ChangeOverlaps[0].Files, ","); got != "src/a.go,src/b.go" {
		t.Fatalf("overlap files = %q", got)
	}

	cc = newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdStatus, DelegationID: first.ID}); err != nil {
		t.Fatalf("status: %v (%s)", err, cc.errs.String())
	}
	lines := cc.outLines()
	if len(lines) != 2 || !overlapTextAssertions(lines[0], first, second, "src/a.go、src/b.go") {
		t.Fatalf("status output does not have exactly the overlap line and the JSON result: %q", lines)
	}
	last := lastOf(t, lines)
	if !json.Valid([]byte(last)) {
		t.Fatalf("the last status line is not JSON: %q", last)
	}
	var res StatusResult
	decode(t, json.RawMessage(last), &res)
	if len(res.ChangeOverlaps) != 1 || res.ChangeOverlaps[0].First.ID != first.ID || res.ChangeOverlaps[0].Second.ID != second.ID {
		t.Fatalf("status json overlaps = %+v", res.ChangeOverlaps)
	}
}

func TestOverlapUsesTheCompleteStoredFileList(t *testing.T) {
	er := newEntryRig(t)
	var files []string
	for i := 0; i <= MaxFilesChanged+4; i++ {
		files = append(files, fmt.Sprintf("here/file-%03d.txt", i))
	}
	overlapFixture(t, er, files, files)

	res := askList(t, er, er.repo, false)
	if len(res.ChangeOverlaps) != 1 {
		t.Fatalf("overlaps = %+v", res.ChangeOverlaps)
	}
	got := res.ChangeOverlaps[0].Files
	if len(got) != len(files) || got[len(got)-1] != files[len(files)-1] {
		t.Fatalf("overlap has %d files, last %q; want all %d through %q", len(got), got[len(got)-1], len(files), files[len(files)-1])
	}
}

func TestOverlapLeavesOutDelegationsNotRunningAndEmptyCases(t *testing.T) {
	cases := []struct {
		name        string
		secondFiles []string
		status      string
		secondRound bool
	}{
		{name: "queued", secondFiles: []string{"src/a.go"}, status: StatusQueued, secondRound: true},
		{name: "quota paused", secondFiles: []string{"src/a.go"}, status: StatusQuotaPaused, secondRound: true},
		{name: "completed", secondFiles: []string{"src/a.go"}, status: StatusCompleted, secondRound: true},
		{name: "no intersection", secondFiles: []string{"src/b.go"}, status: StatusRunning, secondRound: true},
		{name: "no other running delegation", secondRound: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			er := newEntryRig(t)
			first, err := er.store.Load(er.id)
			if err != nil {
				t.Fatal(err)
			}
			saveOverlapRun(t, er, first, 1, StatusRunning, []string{"src/a.go"})
			secondID := er.delegation("overlap-second")
			second, err := er.store.Load(secondID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.secondRound {
				saveOverlapRun(t, er, second, 1, tc.status, tc.secondFiles)
			}
			res := askList(t, er, er.repo, false)
			if len(res.ChangeOverlaps) != 0 || strings.Contains(res.Text, "改动交集：") {
				t.Fatalf("unexpected overlap in list: %+v\n%s", res.ChangeOverlaps, res.Text)
			}
			status, _ := askStatus(t, er.entry, "req-overlap", first.ID)
			if len(status.ChangeOverlaps) != 0 {
				t.Fatalf("unexpected overlap in status: %+v", status.ChangeOverlaps)
			}
		})
	}
}

func TestOverlapFailureOnlyMeansLessOutput(t *testing.T) {
	er := newEntryRig(t)
	first, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	saveOverlapRun(t, er, first, 1, StatusRunning, []string{"src/a.go"})
	secondID := er.delegation("broken-round")
	broken := er.store.RunPath(secondID, 1, RoleImplementer)
	if err := os.MkdirAll(filepath.Dir(broken), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := askList(t, er, er.repo, false)
	if res.Status != "ok" || strings.Contains(res.Text, "改动交集：") {
		t.Fatalf("list did not stay a successful no-overlap view: %+v\n%s", res, res.Text)
	}
	status, _ := askStatus(t, er.entry, "req-overlap", first.ID)
	if status.Status != "ok" || len(status.ChangeOverlaps) != 0 {
		t.Fatalf("status did not stay a successful no-overlap view: %+v", status)
	}
}

func TestOverlapRequiresTheSameSourceRepository(t *testing.T) {
	er := newEntryRig(t)
	first, second := overlapFixture(t, er, []string{"src/a.go"}, []string{"src/a.go"})
	second.Project = projectOf(er.repo)
	second.SourceRepo = filepath.Join(t.TempDir(), "another-source")
	if err := er.store.Save(second); err != nil {
		t.Fatal(err)
	}
	res := askList(t, er, er.repo, false)
	if len(res.Delegations) != 2 {
		t.Fatalf("the different-source delegation is not in the list fixture: %+v", res.Delegations)
	}
	if len(res.ChangeOverlaps) != 0 || strings.Contains(res.Text, "改动交集：") {
		t.Fatalf("different source repositories produced an overlap: %+v\n%s", res.ChangeOverlaps, res.Text)
	}

	// A delegation is never compared with itself, even when two of its
	// repositories have the same relative path.
	alone := newEntryRig(t)
	first, err := alone.store.Load(alone.id)
	if err != nil {
		t.Fatal(err)
	}
	sibling := workspace.RepoTree{
		Kind: workspace.KindSibling, Name: "shared", Rel: "../shared",
		Path: filepath.Join(first.Workspace, "..", "shared"), SourceRepo: filepath.Join(t.TempDir(), "shared-source"),
	}
	first.Repos = []workspace.RepoTree{sibling}
	if err := alone.store.Save(first); err != nil {
		t.Fatal(err)
	}
	run := testRun(first.ID, 1, RoleImplementer, StatusRunning)
	run.FilesChangedAbsolute = []string{
		filepath.Join(first.Workspace, "src", "same.go"),
		filepath.Join(sibling.Path, "src", "same.go"),
	}
	if err := alone.store.SaveRun(run); err != nil {
		t.Fatal(err)
	}
	res = askList(t, alone, alone.repo, false)
	if len(res.ChangeOverlaps) != 0 || strings.Contains(res.Text, "改动交集：") {
		t.Fatalf("one delegation compared with itself: %+v\n%s", res.ChangeOverlaps, res.Text)
	}
}

func TestOverlapFallsBackToTheLatestCompleteRecord(t *testing.T) {
	er := newEntryRig(t)
	first, second := overlapFixture(t, er, []string{"src/a.go"}, []string{"src/a.go"})
	firstRun := testRun(first.ID, 1, RoleImplementer, StatusCompleted)
	firstRun.FilesChangedAbsolute = []string{filepath.Join(first.Workspace, "src", "a.go")}
	firstRun.FilesChanged = []string{"src/a.go"}
	firstRun.FilesChangedCount = 1
	if err := er.store.SaveRun(firstRun); err != nil {
		t.Fatal(err)
	}
	open := testRun(first.ID, 2, RoleReviewer, StatusRunning)
	if err := er.store.SaveRun(open); err != nil {
		t.Fatal(err)
	}

	res := askList(t, er, er.repo, false)
	if len(res.ChangeOverlaps) != 1 || strings.Join(res.ChangeOverlaps[0].Files, ",") != "src/a.go" {
		t.Fatalf("the complete earlier record was not used: %+v", res.ChangeOverlaps)
	}
	status, _ := askStatus(t, er.entry, "req-overlap", first.ID)
	if len(status.ChangeOverlaps) != 1 || status.ChangeOverlaps[0].Second.ID != second.ID {
		t.Fatalf("status did not use the complete earlier record: %+v", status.ChangeOverlaps)
	}
}

func TestChangedFilesBySourceUsesTheLongestWorktreePrefix(t *testing.T) {
	mainWorktree := filepath.Join(string(filepath.Separator), "w", "app")
	d := Delegation{
		ID: "dl-a1b2c3", SourceRepo: filepath.Join(string(filepath.Separator), "src", "app"), Workspace: mainWorktree,
		Repos: []workspace.RepoTree{
			{Kind: workspace.KindSubmodule, Rel: "bridge", Path: filepath.Join(mainWorktree, "bridge"), SourceRepo: filepath.Join(string(filepath.Separator), "src", "app", "bridge")},
			{Kind: workspace.KindSibling, Rel: "../shared", Path: filepath.Join(string(filepath.Separator), "w", "shared"), SourceRepo: filepath.Join(string(filepath.Separator), "src", "shared")},
		},
	}
	got := changedFilesBySource(d, []string{
		filepath.Join(mainWorktree, "src", "main.go"),
		filepath.Join(mainWorktree, "bridge", "internal", "bridge.go"),
		filepath.Join(string(filepath.Separator), "w", "shared", "lib", "shared.go"),
	})
	want := map[string]string{
		filepath.Join(string(filepath.Separator), "src", "app"):           "src/main.go",
		filepath.Join(string(filepath.Separator), "src", "app", "bridge"): "internal/bridge.go",
		filepath.Join(string(filepath.Separator), "src", "shared"):        "lib/shared.go",
	}
	for source, file := range want {
		if len(got[source]) != 1 || !got[source][file] {
			t.Errorf("%s = %v, want only %s", source, got[source], file)
		}
	}
}
