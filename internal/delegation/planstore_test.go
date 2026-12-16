package delegation

import (
	"os"
	"strings"
	"testing"
)

// The plan store keeps one whole text per project, projects apart, and
// refuses empty or overlong text without writing or cutting it.
func TestProjectPlanStoreSetReadAndClear(t *testing.T) {
	dir := t.TempDir()
	project, other := "example.com/项目", "other"
	if _, found, err := ProjectPlanOf(dir, project); err != nil || found {
		t.Fatalf("no plan yet: found %v, err %v", found, err)
	}

	text := "第一行\n\n第三行  "
	plan, err := SetProjectPlan(dir, project, text)
	if err != nil || plan.Text != text || plan.Project != project || plan.UpdatedAt.IsZero() {
		t.Fatalf("set = %+v, err %v", plan, err)
	}
	got, found, err := ProjectPlanOf(dir, project)
	if err != nil || !found || got.Project != project || got.Text != text || got.UpdatedAt.IsZero() {
		t.Fatalf("read = %+v, found %v, err %v, want %+v", got, found, err, plan)
	}
	if _, found, err := ProjectPlanOf(dir, other); err != nil || found {
		t.Fatalf("another project: found %v, err %v", found, err)
	}

	replacement := "替换后的计划"
	if _, err := SetProjectPlan(dir, project, replacement); err != nil {
		t.Fatal(err)
	}
	got, found, err = ProjectPlanOf(dir, project)
	if err != nil || !found || got.Text != replacement {
		t.Fatalf("replacement = %+v, found %v, err %v", got, found, err)
	}

	for _, bad := range []string{"", strings.Repeat("字", MaxProjectPlanRunes+1)} {
		if _, err := SetProjectPlan(dir, project, bad); err == nil {
			t.Fatalf("bad text of %d runes was accepted", len([]rune(bad)))
		}
		got, found, err = ProjectPlanOf(dir, project)
		if err != nil || !found || got.Text != replacement {
			t.Fatalf("a refusal changed the plan: %+v, found %v, err %v", got, found, err)
		}
	}
	full := strings.Repeat("字", MaxProjectPlanRunes)
	if _, err := SetProjectPlan(dir, project, full); err != nil {
		t.Fatalf("at the limit: %v", err)
	}

	if err := ClearProjectPlan(dir, project); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if _, found, err := ProjectPlanOf(dir, project); err != nil || found {
		t.Fatalf("after clear: found %v, err %v", found, err)
	}
	if err := ClearProjectPlan(dir, project); err != nil {
		t.Fatalf("clearing no plan: %v", err)
	}
}

// A damaged plan file fails its reads, and clear still removes it because it
// does not parse what it removes.
func TestProjectPlanStoreDamagedFile(t *testing.T) {
	dir := t.TempDir()
	project := "repo"
	if _, err := SetProjectPlan(dir, project, "有计划"); err != nil {
		t.Fatal(err)
	}
	path := projectPlanPath(dir, project)
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found, err := ProjectPlanOf(dir, project); err == nil || found {
		t.Fatalf("damaged read: found %v, err %v", found, err)
	}
	if err := ClearProjectPlan(dir, project); err != nil {
		t.Fatalf("clearing a damaged plan: %v", err)
	}
	if _, found, err := ProjectPlanOf(dir, project); err != nil || found {
		t.Fatalf("after clearing a damaged plan: found %v, err %v", found, err)
	}
}
