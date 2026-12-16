package delegation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// PlanResult is the answer of `delegate plan`: the plan of the command's
// project as it stands after the command.
type PlanResult struct {
	Command   string     `json:"command"`
	Status    string     `json:"status"`
	Project   string     `json:"project"`
	Found     bool       `json:"found"`
	Text      string     `json:"text,omitempty"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
	Reason    string     `json:"reason,omitempty"`
}

// timeForPerson is a local timestamp in the record views.
func timeForPerson(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04:05")
}

// plan reads, replaces or clears the project plan. It is a local record
// only: nothing here starts a round or judges what the plan means.
func (e *Entry) plan(req EntryRequest, out replyWriter) {
	res := PlanResult{Command: CmdPlan, Status: "ok"}
	all, err := e.opt.Records.List()
	if err != nil && len(all) == 0 {
		res.Status, res.Reason = StatusFailed, "委托记录读不出来："+err.Error()
		_ = out.result(res)
		return
	}
	res.Project = projectForCommandDir(all, req.Cwd)
	if res.Project == "" {
		res.Status, res.Reason = StatusFailed, "当前目录不在仓库里，判定不了项目"
		_ = out.result(res)
		return
	}
	writeError := func(err error, what string) {
		var refusal *ErrProjectPlanProblem
		switch {
		case errors.As(err, &refusal):
			_ = out.errorReply(ErrCodeBadRequest, refusal.Reason)
		default:
			_ = out.errorReply(ErrCodeInternal, what+"："+err.Error())
		}
	}
	switch {
	case req.PlanSet:
		plan, err := SetProjectPlan(e.opt.ConfigDir, res.Project, req.PlanText)
		if err != nil {
			writeError(err, "计划写不下来")
			return
		}
		res.Found, res.Text, res.UpdatedAt = true, plan.Text, &plan.UpdatedAt
	case req.PlanClear:
		if err := ClearProjectPlan(e.opt.ConfigDir, res.Project); err != nil {
			writeError(err, "计划清不掉")
			return
		}
	default:
		plan, found, err := ProjectPlanOf(e.opt.ConfigDir, res.Project)
		if err != nil {
			_ = out.errorReply(ErrCodeInternal, "计划记录读不了："+err.Error())
			return
		}
		res.Found = found
		if found {
			res.Text, res.UpdatedAt = plan.Text, &plan.UpdatedAt
		} else {
			res.Reason = "项目 " + res.Project + " 还没有计划"
		}
	}
	_ = out.result(res)
}

// printPlan prints the plan for a person, or the result as JSON with
// --json. With no plan the standard output stays empty and the explanation
// goes to the standard error; --clear says what happened instead.
func printPlan(call Call, blob json.RawMessage, out, errw io.Writer, fail func(int, string, ...any) error) error {
	var res PlanResult
	if err := json.Unmarshal(blob, &res); err != nil {
		return fail(ExitFailed, "bridge 的结果读不懂：%s", strings.TrimSpace(string(blob)))
	}
	if call.View == ViewJSON {
		fmt.Fprintln(out, string(blob))
	}
	if res.Status != "ok" {
		return &ExitError{Code: ExitFailed, Message: "plan 没有成功：" + orEmpty(res.Reason, "状态是 "+res.Status)}
	}
	if call.View == ViewJSON {
		return nil
	}
	switch {
	case call.PlanClear:
		fmt.Fprintf(out, "项目 %s 的计划已清除\n", res.Project)
	case !res.Found:
		fmt.Fprintln(errw, res.Reason)
	default:
		updated := ""
		if res.UpdatedAt != nil {
			updated = timeForPerson(*res.UpdatedAt)
		}
		fmt.Fprintf(out, "项目 %s 的计划（最后更新 %s）：\n", res.Project, updated)
		_, _ = io.WriteString(out, res.Text)
		if !strings.HasSuffix(res.Text, "\n") {
			_, _ = io.WriteString(out, "\n")
		}
	}
	return nil
}
