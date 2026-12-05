package delegation

import (
	"strings"
	"sync"
	"testing"
)

// The self-decision (ADR 0011): a session's record that it will do a piece of
// work itself, kept on this machine, opening the gate for that session in
// that repository. The reason text never leaves the machine.

func TestRecordSelfDecisionRefusesWhatItCannotHold(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name                        string
		session, repo, kind, reason string
		want                        string
	}{
		{"no session", "", "/work/repo", "small", "一句话", "会话"},
		{"no repository", "s-1", "", "small", "一句话", "仓库"},
		{"no kind", "s-1", "/work/repo", "", "一句话", "reason-kind"},
		{"unknown kind", "s-1", "/work/repo", "quick", "一句话", "reason-kind"},
		{"no reason", "s-1", "/work/repo", "small", "", "reason"},
		{"two lines", "s-1", "/work/repo", "small", "一\n行", "一行"},
		{"too long", "s-1", "/work/repo", "small", strings.Repeat("字", MaxSelfReasonChars+1), "500"},
	}
	for _, c := range cases {
		_, err := RecordSelfDecision(dir, c.session, c.repo, c.kind, c.reason)
		var refusal *ErrSelfDecisionProblem
		if !asRefusal(err, &refusal) || !strings.Contains(refusal.Reason, c.want) {
			t.Errorf("%s: err = %v, want a refusal about %q", c.name, err, c.want)
		}
		if all, err := SelfDecisionsOf(dir); err != nil || len(all) != 0 {
			t.Errorf("%s: records = %v %v", c.name, all, err)
		}
	}
}

func asRefusal(err error, out **ErrSelfDecisionProblem) bool {
	if err == nil {
		return false
	}
	refusal, ok := err.(*ErrSelfDecisionProblem)
	if ok {
		*out = refusal
	}
	return ok
}

func TestRecordSelfDecisionReplacesThePair(t *testing.T) {
	dir := t.TempDir()
	first, err := RecordSelfDecision(dir, "s-1", "/work/repo", "small", "第一次")
	if err != nil {
		t.Fatal(err)
	}
	if !ValidSelfDecisionID(first.ID) {
		t.Fatalf("id = %q", first.ID)
	}
	second, err := RecordSelfDecision(dir, "s-1", "/work/repo/", "discussion", "第二次")
	if err != nil {
		t.Fatal(err)
	}
	all, err := SelfDecisionsOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].ID != second.ID || all[0].Kind != "discussion" || all[0].SessionID != "s-1" {
		t.Fatalf("records = %+v", all)
	}
	// Another session, another repository: its own record.
	if _, err := RecordSelfDecision(dir, "s-2", "/work/repo", "small", "另一个会话"); err != nil {
		t.Fatal(err)
	}
	if all, _ := SelfDecisionsOf(dir); len(all) != 2 {
		t.Fatalf("records = %+v", all)
	}
}

// Decisions recorded at once all land: the CLI and the MCP tool are their own
// processes, so the read-modify-write is guarded by a lock across them.
func TestRecordSelfDecisionSurvivesConcurrency(t *testing.T) {
	dir := t.TempDir()
	const writers = 8
	sessions := make([]string, writers)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		session := "s-" + string(rune('a'+w))
		sessions[w] = session
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := RecordSelfDecision(dir, session, "/work/repo", "small", "并发记录"); err != nil {
				t.Errorf("record %s: %v", session, err)
			}
		}()
	}
	wg.Wait()
	all, err := SelfDecisionsOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != writers {
		t.Fatalf("records = %d, want %d", len(all), writers)
	}
	seen := map[string]bool{}
	for _, sd := range all {
		seen[sd.SessionID] = true
	}
	for _, session := range sessions {
		if !seen[session] {
			t.Fatalf("the decision of %s was lost", session)
		}
	}
}

// The entry records what the command line or an MCP tool sends: the session
// of the request, the repository it names or its working directory.
func TestEntryDecideRecordsTheSessionOfTheRequest(t *testing.T) {
	er := newEntryRig(t)
	c := dialEntry(t, er.entry)
	req := request(CmdDecide, "req-1", "")
	req.SessionID = "sess-commander"
	req.Cwd = er.repo
	req.ReasonKind = "user_asked"
	req.Reason = "用户点名要我改"
	c.send(req)
	_, result := c.answer()
	var res DecideResult
	decode(t, result.Result, &res)
	if res.Status != "ok" || !ValidSelfDecisionID(res.ID) || res.Session != "sess-commander" || res.Kind != "user_asked" {
		t.Fatalf("decide = %+v", res)
	}
	all, err := SelfDecisionsOf(er.cfgDir)
	if err != nil || len(all) != 1 || all[0].SessionID != "sess-commander" || all[0].Reason != "用户点名要我改" {
		t.Fatalf("records = %+v %v", all, err)
	}

	// A bad kind is the command line's own mistake.
	req = request(CmdDecide, "req-2", "")
	req.SessionID = "sess-commander"
	req.Cwd = er.repo
	req.ReasonKind = "quick"
	req.Reason = "快"
	c = dialEntry(t, er.entry)
	c.send(req)
	reply, err := c.reply()
	if err != nil {
		t.Fatal(err)
	}
	if reply.Type != ReplyError || !strings.Contains(reply.Message, "reason-kind") {
		t.Fatalf("a bad kind = %+v", reply)
	}
}

// The command line takes the session out of the engine's environment: what
// the engine sets for the processes it starts, the record holds.
func TestClientDecideCarriesTheEngineSession(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	cc.Env = append(cc.Env, "FAKE_SESSION_ID=sess-from-env")
	if err := cc.Run(Call{Command: CmdDecide, ReasonKind: "small", Reason: "事小",
		Repo: er.repo}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	all, err := SelfDecisionsOf(er.cfgDir)
	if err != nil || len(all) != 1 {
		t.Fatalf("records = %+v %v", all, err)
	}
	if all[0].SessionID != "sess-from-env" {
		t.Fatalf("session = %q, want sess-from-env", all[0].SessionID)
	}
	// The decision opens the gate for that session in that repository.
	v := GateCheck(editOf("sess-from-env", er.repo, er.repo+"/main.go"),
		GateCheckOptions{ConfigDir: er.cfgDir})
	if !v.Allow {
		t.Fatalf("gate after the decision = %+v", v)
	}
}
