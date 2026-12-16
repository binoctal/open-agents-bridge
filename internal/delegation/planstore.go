package delegation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// A project plan is the commander's note across the delegations of one
// project. It is only recorded and shown here: nothing in the bridge judges
// it, acts on it, or sends it away.

// MaxProjectPlanRunes bounds the text of one project plan. The CLI and MCP
// help repeat the number; change them together with this constant.
const MaxProjectPlanRunes = 4000

// ProjectPlan is the plan of one project, kept on this machine.
type ProjectPlan struct {
	Project   string    `json:"project"`
	Text      string    `json:"text"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// ErrProjectPlanProblem is the refusal of a plan that cannot be recorded;
// its text is for the user as it is.
type ErrProjectPlanProblem struct{ Reason string }

func (e *ErrProjectPlanProblem) Error() string { return e.Reason }

func projectPlanRefuse(why string) (ProjectPlan, error) {
	return ProjectPlan{}, &ErrProjectPlanProblem{Reason: why}
}

// projectPlanPath is the file of one project's plan. The project name can
// hold a slash, so the file is named by a hash of it; the project inside the
// file is the readable key.
func projectPlanPath(configDir, project string) string {
	sum := sha256.Sum256([]byte(project))
	return filepath.Join(configDir, "plans", "plan-"+hex.EncodeToString(sum[:])+".json")
}

func validProjectPlanText(text string) error {
	switch n := len([]rune(text)); {
	case n == 0:
		return &ErrProjectPlanProblem{Reason: "计划文本不能为空"}
	case n > MaxProjectPlanRunes:
		return &ErrProjectPlanProblem{Reason: fmt.Sprintf("计划文本不能超过 %d 码点", MaxProjectPlanRunes)}
	}
	return nil
}

// SetProjectPlan replaces the plan of one project whole.
func SetProjectPlan(configDir, project, text string) (ProjectPlan, error) {
	if project == "" {
		return projectPlanRefuse("没有给出项目名，计划无处存放")
	}
	if err := validProjectPlanText(text); err != nil {
		return ProjectPlan{}, err
	}
	plan := ProjectPlan{Project: project, Text: text, UpdatedAt: time.Now()}
	path := projectPlanPath(configDir, project)
	err := updateLockedFile(path, func([]byte) ([]byte, error) {
		data, err := json.MarshalIndent(plan, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	})
	if err != nil {
		return ProjectPlan{}, err
	}
	return plan, nil
}

// ProjectPlanOf reads the plan of one project; found is false when there is
// none. A damaged file is an error, never a silently empty plan.
func ProjectPlanOf(configDir, project string) (plan ProjectPlan, found bool, err error) {
	path := projectPlanPath(configDir, project)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ProjectPlan{}, false, nil
	}
	if err != nil {
		return ProjectPlan{}, false, err
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		return ProjectPlan{}, false, fmt.Errorf("%s 读不了：%w", filepath.Base(path), err)
	}
	if plan.Project != project {
		return ProjectPlan{}, false, fmt.Errorf("%s 读不了：文件里的项目名不是 %s", filepath.Base(path), project)
	}
	return plan, true, nil
}

// ClearProjectPlan removes the plan of one project. It does not read the
// file first: a damaged file can be cleared too. A project that has no plan
// is already clear.
func ClearProjectPlan(configDir, project string) error {
	if project == "" {
		return &ErrProjectPlanProblem{Reason: "没有给出项目名，计划无处清除"}
	}
	path := projectPlanPath(configDir, project)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	unlock, err := lockPath(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
