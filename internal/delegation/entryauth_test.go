package delegation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Standing authorizations are added, listed oldest first and removed through
// the local command line. The user's words stay exactly as given.
func TestAuthAddListAndRemoveThroughTheCommandLine(t *testing.T) {
	er := newEntryRig(t)

	cc := newClient(t, er)
	if err := cc.Run(Call{Command: CmdAuth}); err != nil {
		t.Fatalf("empty list: %v", err)
	}
	if !strings.Contains(cc.out.String(), "还没有持续授权记录") {
		t.Fatalf("empty list printed %q", cc.out.String())
	}

	firstWords := "  这批全部收官不用再问。\n第二行也照原话  "
	first := addAuthForTest(t, er, "这批收官", firstWords)
	second := addAuthForTest(t, er, "这轮委托", "可以继续")
	if !ValidStandingAuthorizationID(first.ID) || !ValidStandingAuthorizationID(second.ID) || first.ID == second.ID {
		t.Fatalf("ids = %q, %q", first.ID, second.ID)
	}

	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdAuth}); err != nil {
		t.Fatalf("list: %v", err)
	}
	text := cc.out.String()
	firstAt, secondAt := strings.Index(text, first.ID), strings.Index(text, second.ID)
	if firstAt < 0 || secondAt < 0 || firstAt > secondAt || !strings.Contains(text, "范围：这批收官") || !strings.Contains(text, firstWords) {
		t.Fatalf("list output:\n%s", text)
	}

	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdAuth, View: ViewJSON}); err != nil {
		t.Fatalf("json: %v", err)
	}
	var res AuthResult
	if err := json.Unmarshal(cc.out.Bytes(), &res); err != nil || len(res.Records) != 2 || res.Records[0].UserSaid != firstWords {
		t.Fatalf("json result = %+v, err %v, raw %s", res, err, cc.out.String())
	}

	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdAuth, AuthRemove: true, AuthID: first.ID}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !strings.Contains(cc.out.String(), "已删除持续授权 "+first.ID) {
		t.Fatalf("remove printed %q", cc.out.String())
	}
	all, err := StandingAuthorizationsOf(er.cfgDir)
	if err != nil || len(all) != 1 || all[0].ID != second.ID {
		t.Fatalf("records after remove = %+v, err %v", all, err)
	}
}

func addAuthForTest(t *testing.T, er *entryRig, scope, words string) StandingAuthorization {
	t.Helper()
	cc := newClient(t, er)
	if err := cc.Run(Call{Command: CmdAuth, AuthAdd: true, Scope: scope, Reason: words}); err != nil {
		t.Fatalf("add %s: %v (%s)", scope, err, cc.errs.String())
	}
	if !strings.Contains(cc.out.String(), "原话："+words) || !strings.Contains(cc.out.String(), "范围："+scope) {
		t.Fatalf("add printed:\n%s", cc.out.String())
	}
	all, err := StandingAuthorizationsOf(er.cfgDir)
	if err != nil || len(all) == 0 {
		t.Fatalf("records = %+v, err %v", all, err)
	}
	return all[len(all)-1]
}

// Missing parameters, overlong fields and malformed remove ids are refused;
// no partial record is written and no overlong text is cut.
func TestAuthRefusesWhatItCannotRecord(t *testing.T) {
	er := newEntryRig(t)
	cases := []struct {
		name string
		call Call
		want string
	}{
		{"add without scope", Call{Command: CmdAuth, AuthAdd: true, Reason: "可以继续"}, "--scope"},
		{"add with spaces for scope", Call{Command: CmdAuth, AuthAdd: true, Scope: " \n\t", Reason: "可以继续"}, "--scope"},
		{"add without user-said", Call{Command: CmdAuth, AuthAdd: true, Scope: "这轮"}, "--user-said"},
		{"add with spaces for user-said", Call{Command: CmdAuth, AuthAdd: true, Scope: "这轮", Reason: " \n\t"}, "--user-said"},
		{"overlong scope", Call{Command: CmdAuth, AuthAdd: true, Scope: strings.Repeat("范", MaxStandingAuthorizationScopeRunes+1), Reason: "可以继续"}, "120"},
		{"overlong user-said", Call{Command: CmdAuth, AuthAdd: true, Scope: "这轮", Reason: strings.Repeat("原", MaxStandingAuthorizationUserSaidRunes+1)}, "500"},
		{"bad remove id", Call{Command: CmdAuth, AuthRemove: true, AuthID: "sa-ABC"}, "sa-"},
		{"remove without id", Call{Command: CmdAuth, AuthRemove: true}, "sa-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cc := newClient(t, er)
			err := cc.Run(tc.call)
			if exit := exitOf(t, err); exit.Code != ExitUsage || !strings.Contains(exit.Message, tc.want) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	if all, err := StandingAuthorizationsOf(er.cfgDir); err != nil || len(all) != 0 {
		t.Fatalf("records = %+v, err %v", all, err)
	}

	fullScope := strings.Repeat("范", MaxStandingAuthorizationScopeRunes)
	fullWords := strings.Repeat("原", MaxStandingAuthorizationUserSaidRunes)
	cc := newClient(t, er)
	if err := cc.Run(Call{Command: CmdAuth, AuthAdd: true, Scope: fullScope, Reason: fullWords}); err != nil {
		t.Fatalf("at the limits: %v", err)
	}
	all, err := StandingAuthorizationsOf(er.cfgDir)
	if err != nil || len(all) != 1 || all[0].Scope != fullScope || all[0].UserSaid != fullWords {
		t.Fatalf("records at the limits = %+v, err %v", all, err)
	}

	cc = newClient(t, er)
	err = cc.Run(Call{Command: CmdAuth, AuthRemove: true, AuthID: "sa-zzzzzz"})
	if exit := exitOf(t, err); exit.Code != ExitFailed || !strings.Contains(exit.Message, "没有这条") {
		t.Fatalf("removing a missing id: %v", err)
	}
}

// A broken JSON result is never written to the standard output before the
// command says it cannot read it.
func TestAuthJSONParsesBeforePrinting(t *testing.T) {
	var out bytes.Buffer
	err := printAuth(Call{Command: CmdAuth, View: ViewJSON}, json.RawMessage("{broken"), &out, func(code int, format string, args ...any) error {
		return &ExitError{Code: code, Message: fmt.Sprintf(format, args...)}
	})
	if exit := exitOf(t, err); exit.Code != ExitFailed || !strings.Contains(exit.Message, "读不懂") {
		t.Fatalf("broken json: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("broken json reached stdout: %q", out.String())
	}
}

// An empty records list stays out of the JSON, as the optional record and
// removed fields do.
func TestAuthResultOmitsEmptyRecords(t *testing.T) {
	blob, err := json.Marshal(AuthResult{Command: CmdAuth, Status: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), `"records"`) {
		t.Fatalf("empty records were written: %s", blob)
	}
}
