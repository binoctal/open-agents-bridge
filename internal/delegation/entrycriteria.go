package delegation

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// CriteriaResult is the answer of `delegate criteria`: the criteria frozen
// at the first implementation round, withdrawn ones included, as the record
// keeps them, and Text, the same list ready to paste as the section of a
// message.
type CriteriaResult struct {
	Command      string           `json:"command"`
	DelegationID string           `json:"delegationId"`
	Status       string           `json:"status"`
	Reason       string           `json:"reason,omitempty"`
	Frozen       bool             `json:"frozen"`
	Criteria     []BriefCriterion `json:"criteria"`
	Withdrawn    []string         `json:"withdrawn"`
	Text         string           `json:"text"`
}

// criteria reads the frozen criteria off the record. It changes nothing.
func (e *Entry) criteria(req EntryRequest, out replyWriter) {
	res := CriteriaResult{Command: CmdCriteria, DelegationID: req.DelegationID, Status: "ok", Criteria: []BriefCriterion{}, Withdrawn: []string{}}
	d, err := e.opt.Records.Load(req.DelegationID)
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
		_ = out.result(res)
		return
	}
	if len(d.Criteria) == 0 {
		res.Reason = "标准还没有冻结：第一轮实现开始时才冻结。冻结前以你自己写的【完成标准】为准"
		_ = out.result(res)
		return
	}
	res.Frozen = true
	res.Criteria = d.Criteria
	res.Text = CriteriaSection(d.Criteria)
	for _, c := range d.Criteria {
		if c.Void() {
			res.Withdrawn = append(res.Withdrawn, c.ID)
		}
	}
	_ = out.result(res)
}

// CriteriaSection is the section of a message holding the criteria, one per
// line, in the words they were frozen with.
func CriteriaSection(criteria []BriefCriterion) string {
	var s strings.Builder
	s.WriteString("【" + SectionCriteria + "】\n")
	for _, c := range criteria {
		s.WriteString(c.ID + " " + c.Text + "\n")
	}
	return s.String()
}

// printCriteria prints the section to paste, or the result as JSON. When
// nothing is frozen yet the reason goes to the standard error: the
// standard output stays empty, so it is never pasted as a section.
func printCriteria(call Call, blob json.RawMessage, out, errw io.Writer, fail func(int, string, ...any) error) error {
	var res CriteriaResult
	if err := json.Unmarshal(blob, &res); err != nil {
		return fail(ExitFailed, "bridge 的结果读不懂：%s", strings.TrimSpace(string(blob)))
	}
	if call.View == ViewJSON {
		fmt.Fprintln(out, string(blob))
	}
	if res.Status != "ok" {
		return &ExitError{Code: ExitFailed, Message: "criteria 没有成功：" + orEmpty(res.Reason, "状态是 "+res.Status)}
	}
	if call.View != ViewJSON {
		if res.Frozen {
			fmt.Fprint(out, res.Text)
		} else {
			fmt.Fprintln(errw, res.Reason)
		}
	}
	return nil
}
