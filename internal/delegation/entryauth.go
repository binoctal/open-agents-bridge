package delegation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// AuthResult is the answer of `delegate auth`: the record written or
// removed, or every record when the command only lists them.
type AuthResult struct {
	Command string                  `json:"command"`
	Status  string                  `json:"status"`
	Record  *StandingAuthorization  `json:"record,omitempty"`
	Records []StandingAuthorization `json:"records,omitempty"`
	Removed string                  `json:"removed,omitempty"`
	Reason  string                  `json:"reason,omitempty"`
}

// auth records, lists or removes standing authorizations. It never consumes
// them: they are evidence for the commander and the user, not a gate input.
func (e *Entry) auth(req EntryRequest, out replyWriter) {
	res := AuthResult{Command: CmdAuth, Status: "ok", Records: []StandingAuthorization{}}
	problem := func(err error, what string) {
		var refusal *ErrStandingAuthorizationProblem
		if errors.As(err, &refusal) {
			_ = out.errorReply(ErrCodeBadRequest, refusal.Reason)
		} else {
			_ = out.errorReply(ErrCodeInternal, what+"："+err.Error())
		}
	}
	switch {
	case req.AuthAdd:
		record, err := AddStandingAuthorization(e.opt.ConfigDir, req.Scope, req.Reason)
		if err != nil {
			problem(err, "持续授权写不下来")
			return
		}
		res.Record = &record
	case req.AuthRemove:
		found, err := RemoveStandingAuthorization(e.opt.ConfigDir, req.AuthID)
		if err != nil {
			problem(err, "持续授权删不掉")
			return
		}
		if !found {
			res.Status, res.Reason = StatusFailed, "没有这条持续授权："+req.AuthID
		} else {
			res.Removed = req.AuthID
		}
	default:
		records, err := StandingAuthorizationsOf(e.opt.ConfigDir)
		if err != nil {
			_ = out.errorReply(ErrCodeInternal, "持续授权记录读不了："+err.Error())
			return
		}
		res.Records = append(res.Records, records...)
	}
	_ = out.result(res)
}

func printStandingAuthorization(out io.Writer, record StandingAuthorization) {
	fmt.Fprintf(out, "%s  %s\n范围：%s\n原话：%s\n", record.ID, timeForPerson(record.At), record.Scope, record.UserSaid)
}

// printAuth prints the records for a person, or the result as JSON with
// --json. The user's words are printed as recorded; the command only adds
// labels around them.
func printAuth(call Call, blob json.RawMessage, out io.Writer, fail func(int, string, ...any) error) error {
	var res AuthResult
	if err := json.Unmarshal(blob, &res); err != nil {
		return fail(ExitFailed, "bridge 的结果读不懂：%s", strings.TrimSpace(string(blob)))
	}
	if call.View == ViewJSON {
		fmt.Fprintln(out, string(blob))
	}
	if res.Status != "ok" {
		return &ExitError{Code: ExitFailed, Message: "auth 没有成功：" + orEmpty(res.Reason, "状态是 "+res.Status)}
	}
	if call.View == ViewJSON {
		return nil
	}
	switch {
	case call.AuthAdd && res.Record != nil:
		printStandingAuthorization(out, *res.Record)
	case call.AuthRemove:
		fmt.Fprintf(out, "已删除持续授权 %s\n", res.Removed)
	case len(res.Records) == 0:
		fmt.Fprintln(out, "还没有持续授权记录")
	default:
		for i, record := range res.Records {
			if i > 0 {
				fmt.Fprintln(out)
			}
			printStandingAuthorization(out, record)
		}
	}
	return nil
}
