package delegation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The project plan is read, replaced and cleared through the local command
// line; without a plan the standard output is empty and the reason is on the
// standard error.
func TestPlanThroughTheCommandLine(t *testing.T) {
	er := newEntryRig(t)
	project := projectOf(er.repo)

	cc := newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdPlan}); err != nil {
		t.Fatalf("read without a plan: %v", err)
	}
	if cc.out.Len() != 0 || !strings.Contains(cc.errs.String(), "还没有计划") {
		t.Fatalf("without a plan: stdout %q, stderr %q", cc.out.String(), cc.errs.String())
	}

	text := "第一步：收官日志改进\n\n第二步：处理授权记录"
	cc = newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdPlan, PlanSet: true, PlanText: text}); err != nil {
		t.Fatalf("set: %v (%s)", err, cc.errs.String())
	}
	if !strings.Contains(cc.out.String(), "项目 "+project+" 的计划（最后更新 ") || !strings.Contains(cc.out.String(), text) {
		t.Fatalf("set printed:\n%s", cc.out.String())
	}
	plan, found, err := ProjectPlanOf(er.cfgDir, project)
	if err != nil || !found || plan.Text != text || plan.UpdatedAt.IsZero() {
		t.Fatalf("stored plan = %+v, found %v, err %v", plan, found, err)
	}

	cc = newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdPlan}); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(cc.out.String(), text) || !strings.Contains(cc.out.String(), "最后更新") {
		t.Fatalf("read printed:\n%s", cc.out.String())
	}

	cc = newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdPlan, View: ViewJSON}); err != nil {
		t.Fatalf("json: %v", err)
	}
	var res PlanResult
	if err := json.Unmarshal(cc.out.Bytes(), &res); err != nil || !res.Found || res.Text != text || res.Project != project || res.UpdatedAt == nil {
		t.Fatalf("json result = %+v, err %v, raw %s", res, err, cc.out.String())
	}

	cc = newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdPlan, PlanClear: true}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if !strings.Contains(cc.out.String(), "已清除") {
		t.Fatalf("clear printed %q", cc.out.String())
	}
	if _, found, err := ProjectPlanOf(er.cfgDir, project); err != nil || found {
		t.Fatalf("after clear: found %v, err %v", found, err)
	}
}

// A plan outside 1..4000 runes is refused whole: nothing is written and
// nothing is cut to fit.
func TestPlanRefusesEmptyAndOverlongText(t *testing.T) {
	er := newEntryRig(t)
	project := projectOf(er.repo)
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"empty", "", "不能为空"},
		{"overlong", strings.Repeat("字", MaxProjectPlanRunes+1), "4000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := newClient(t, er)
			cc.Dir = er.repo
			err := cc.Run(Call{Command: CmdPlan, PlanSet: true, PlanText: tc.text})
			if exit := exitOf(t, err); exit.Code != ExitUsage || !strings.Contains(exit.Message, tc.want) {
				t.Fatalf("err = %v", err)
			}
			if _, found, readErr := ProjectPlanOf(er.cfgDir, project); readErr != nil || found {
				t.Fatalf("a refused plan was written: found %v, err %v", found, readErr)
			}
		})
	}

	full := strings.Repeat("字", MaxProjectPlanRunes)
	cc := newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdPlan, PlanSet: true, PlanText: full}); err != nil {
		t.Fatalf("4000 runes: %v", err)
	}
	plan, found, err := ProjectPlanOf(er.cfgDir, project)
	if err != nil || !found || plan.Text != full || len([]rune(plan.Text)) != MaxProjectPlanRunes {
		t.Fatalf("stored full plan length = %d, found %v, err %v", len([]rune(plan.Text)), found, err)
	}
}

// Clearing does not parse the current file, so a damaged plan can still be
// removed; reading one fails loudly instead.
func TestPlanClearDoesNotDependOnADamagedFile(t *testing.T) {
	er := newEntryRig(t)
	project := projectOf(er.repo)
	path := projectPlanPath(er.cfgDir, project)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	cc := newClient(t, er)
	cc.Dir = er.repo
	err := cc.Run(Call{Command: CmdPlan})
	if exit := exitOf(t, err); exit.Code != ExitFailed || !strings.Contains(exit.Message, "读不了") {
		t.Fatalf("reading a damaged plan: %v", err)
	}

	cc = newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdPlan, PlanClear: true}); err != nil {
		t.Fatalf("clearing a damaged plan: %v", err)
	}
	if _, found, err := ProjectPlanOf(er.cfgDir, project); err != nil || found {
		t.Fatalf("after clearing a damaged plan: found %v, err %v", found, err)
	}
}

// A broken JSON result is never written to the standard output before the
// command says it cannot read it.
func TestPlanJSONParsesBeforePrinting(t *testing.T) {
	var out, errw bytes.Buffer
	err := printPlan(Call{Command: CmdPlan, View: ViewJSON}, json.RawMessage("{broken"), &out, &errw, func(code int, format string, args ...any) error {
		return &ExitError{Code: code, Message: fmt.Sprintf(format, args...)}
	})
	if exit := exitOf(t, err); exit.Code != ExitFailed || !strings.Contains(exit.Message, "读不懂") {
		t.Fatalf("broken json: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("broken json reached stdout: %q", out.String())
	}
}
