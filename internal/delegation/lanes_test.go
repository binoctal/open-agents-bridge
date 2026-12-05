package delegation

import (
	"testing"
)

// inProject files a delegation of the rig under a project, as init does.
func inProject(t *testing.T, r *rig, id, project string) {
	t.Helper()
	d, err := r.store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	d.Project = project
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
}

// ADR 0012: rounds of different delegations run side by side, of one
// project or of two.
func TestRoundsOfDifferentDelegationsRunSideBySide(t *testing.T) {
	r := newRig(t)
	other := r.delegation("other")
	same := r.delegation("same")
	inProject(t, r, r.id, "acme/web")
	inProject(t, r, other, "acme/api")
	inProject(t, r, same, "acme/web")
	r.plan(RoleReviewer, plans(
		script("慢批", "sleep 1500", "text 慢批看完了"),
		script("快批", "text 快批看完了"),
		script("后批", "text 后批看完了")))

	slow := r.submit(RoleReviewer, "看慢批")
	r.waitPrompt(RoleReviewer, 1)
	later := r.submit(RoleReviewer, "看后批", to(same))
	fast := r.submit(RoleReviewer, "看快批", to(other))

	assertStatus(t, r.wait(fast), StatusCompleted)
	assertStatus(t, r.wait(later), StatusCompleted)
	if slow.Finished() {
		t.Fatal("the slow round ended before the two others; want all three side by side")
	}
	assertStatus(t, r.wait(slow), StatusCompleted)
}

// Each project keeps its own implementer session: a round of another project
// in between does not take it away.
func TestEachProjectKeepsItsOwnImplementerSession(t *testing.T) {
	r := newRig(t)
	other := r.delegation("other")
	inProject(t, r, r.id, "acme/web")
	inProject(t, r, other, "acme/api")
	r.plan(RoleImplementer, script("work", "text 做完了"))

	assertStatus(t, r.wait(r.submit(RoleImplementer, "work 1")), StatusCompleted)
	started := r.count(RoleImplementer)
	assertStatus(t, r.wait(r.submit(RoleImplementer, "work 2", to(other))), StatusCompleted)
	assertStatus(t, r.wait(r.submit(RoleImplementer, "work 3")), StatusCompleted)
	if got := r.count(RoleImplementer); got != started+1 {
		t.Errorf("%d implementer processes started, want %d: the third round goes on with the first one's session", got, started+1)
	}
}

// A delegation made before projects runs in the lane of its source repository.
// ADR 0012: the lane is the delegation, whatever project or repository it
// belongs to.
func TestLaneIsTheDelegation(t *testing.T) {
	cases := []struct {
		d    Delegation
		want string
	}{
		{Delegation{ID: "dl-a", Project: "acme/web", SourceRepo: "/src/web"}, "delegation:dl-a"},
		{Delegation{ID: "dl-a", SourceRepo: "/src/web"}, "delegation:dl-a"},
		{Delegation{ID: "dl-a"}, "delegation:dl-a"},
	}
	for _, c := range cases {
		if got := laneOf(c.d); got != c.want {
			t.Errorf("laneOf(%+v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func runOf(t *testing.T, r *rig, id string, n int) Run {
	t.Helper()
	run, err := r.store.LoadRun(id, n)
	if err != nil {
		t.Fatal(err)
	}
	return run
}
