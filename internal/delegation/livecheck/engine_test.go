//go:build livecheck

package livecheck

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// authFrames lists the identity notifications the tap saw.
func (r *rig) authFrames() []tapFrame {
	var out []tapFrame
	for _, f := range r.tap() {
		if strings.HasPrefix(f.Note, "_auth/status_update") {
			out = append(out, f)
		}
	}
	return out
}

// keyPaths lists every key of a decoded JSON value, with its path.
func keyPaths(v interface{}, prefix string) []string {
	var out []string
	switch x := v.(type) {
	case map[string]interface{}:
		for k, item := range x {
			path := prefix + "." + k
			if _, isMap := item.(map[string]interface{}); !isMap {
				if list, isList := item.([]interface{}); !isList || len(list) > 0 {
					path += fmt.Sprintf("=%v", item)
				}
			}
			out = append(out, path)
			out = append(out, keyPaths(item, prefix+"."+k)...)
		}
	case []interface{}:
		for i, item := range x {
			out = append(out, keyPaths(item, fmt.Sprintf("%s[%d]", prefix, i))...)
		}
	}
	return out
}

// reportAuth logs the identity notifications since the last report.
func (r *rig) reportAuth(when string, seen *int) {
	frames := r.authFrames()
	r.t.Logf("%s: %d identity notifications in all, %d new; the bridge's last authKind=%q", when, len(frames), len(frames)-*seen, r.authKind())
	for ; *seen < len(frames); *seen++ {
		f := frames[*seen]
		var m map[string]interface{}
		_ = json.Unmarshal([]byte(f.Line), &m)
		status := dig(m, "params", "authStatus")
		var named []string
		for _, path := range keyPaths(status, "authStatus") {
			if len(path) > 200 {
				path = path[:200] + "…"
			}
			named = append(named, path)
		}
		r.t.Logf("       [%dms] %s", f.T, strings.Join(named, " "))
	}
}

// TestAuthStatusUpdate records, for each credential and for none, when the
// engine's identity notification arrives relative to the creation of the
// session, what it says, whether it names an account or an organization,
// and whether it comes again once a login file appears mid-session.
func TestAuthStatusUpdate(t *testing.T) {
	requireLive(t)
	for _, cred := range []string{"api_key", "auth_token", "oauth_token", "none"} {
		t.Run(cred, func(t *testing.T) {
			r := newRig(t, rigOptions{tap: true})
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			id := identity{cred: cred}
			if cred == "none" {
				id = identity{}
			}
			r.start(id, "default")
			_, _, _, tNewResp, ok := r.tapExchange("session/new")
			seen := 0
			r.reportAuth("after the session was created", &seen)
			for _, f := range r.authFrames() {
				t.Logf("       the first notification came %dms after the session/new response (negative: before)", f.T-tNewResp)
				break
			}
			if !ok {
				t.Logf("no session/new response in the tap")
			}
			r.runStep(readStep)
			time.Sleep(1500 * time.Millisecond)
			r.reportAuth("after a turn", &seen)
			// A login that appears while the session runs.
			writeFile(t, filepath.Join(r.roleDir, ".credentials.json"), `{"claudeAiOauth":{"accessToken":"`+markOAuth+`","refreshToken":"`+markOAuth+`-refresh","expiresAt":"2099-01-01T00:00:00.000Z","subscriptionType":"max","scopes":["user:inference"]}}`)
			r.runStep(readStep)
			time.Sleep(2500 * time.Millisecond)
			r.reportAuth("after a login file appeared and another turn ran", &seen)
		})
	}
}

var sleepIn = regexp.MustCompile(`(^| )(sleep [0-9]+)`)

// sleepers lists the sleep processes an experiment's session left behind.
func (r *rig) sleepers() []string {
	var out []string
	for _, p := range procs(rigEnv + "=" + r.id) {
		if m := sleepIn.FindStringSubmatch(p.Cmd); m != nil {
			out = append(out, fmt.Sprintf("pid=%d ppid=%d %s", p.PID, p.PPID, m[2]))
		}
	}
	return out
}

// TestProcessesDoNotOutliveTheSession starts a sleep of ten minutes in a
// real session — as a background command of the shell tool, or detached
// inside the command — ends the session, and checks that nothing of it is
// left. Measured on 2026-11-29 before the session mark existed: the engine
// ended the background command and refused a plain `&`, and a `nohup … &`
// outlived the session.
func TestProcessesDoNotOutliveTheSession(t *testing.T) {
	requireLive(t)
	cases := []struct {
		name, command string
		background    bool
		// runs says the sleep is expected to be running before the end.
		runs bool
	}{
		{"run_in_background", "sleep 600", true, true},
		{"ampersand-in-command", "sleep 601 >/dev/null 2>&1 & echo started", false, false},
		{"nohup-in-command", "nohup sleep 602 >/dev/null 2>&1 & echo started", false, true},
		{"setsid-in-command", "setsid nohup sleep 603 >/dev/null 2>&1 & echo started", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			r.start(identity{cred: "api_key"}, "default")
			input := map[string]interface{}{"command": c.command}
			if c.background {
				input["run_in_background"] = true
				input["description"] = "livecheck sleep"
			}
			mark := r.log.mark()
			r.runStep(tool("Bash", input))
			for _, req := range permsSince(r.log.since(mark)) {
				t.Logf("       request %s", permLine(req))
			}
			time.Sleep(1500 * time.Millisecond)
			during := r.sleepers()
			if c.runs && len(during) == 0 {
				t.Errorf("the sleep is not running while the session runs, so the end of the session proves nothing:\n%s", r.trace())
			}
			if !c.runs && len(during) > 0 {
				t.Errorf("the engine let the sleep run after the command returned: %v", during)
			}
			r.stop()
			var after []string
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(250 * time.Millisecond) {
				after = r.sleepers()
				if len(after) == 0 || time.Now().After(deadline) {
					break
				}
			}
			t.Logf("RESULT %s: while the session ran %v; after the session ended %v", c.name, during, after)
			if len(after) > 0 {
				t.Errorf("still running after the session ended: %v", after)
			}
			// For the record only: another experiment of another test binary
			// may hold a live marked session while this one runs.
			for _, p := range procs(protocol.SessionMarkEnv + "=") {
				t.Logf("       carries a session mark: pid=%d ppid=%d %s", p.PID, p.PPID, p.Cmd)
			}
		})
	}
}

// TestPermissionAskRules forces a request for calls the engine lets through
// on its own, by asking for everything in the committed project
// configuration, and reports the kind and title such requests carry.
func TestPermissionAskRules(t *testing.T) {
	requireLive(t)
	r := newRig(t, rigOptions{project: map[string]string{"settings.json": `{"permissions":{"ask":["Read","Edit","Write","Bash","WebFetch","TodoWrite"]}}`}})
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	r.start(identity{cred: "api_key"}, "default")
	for _, s := range matrixSteps(r) {
		r.runStep(s)
	}
}

var _ = protocol.MessageTypeStatus
