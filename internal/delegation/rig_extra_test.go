package delegation

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// The rest of what the tests ask of the rig: changes to the configuration,
// requests that are not queued, and small comparisons.

// setTimeout changes the time limit of a round in the configuration: the
// configured minutes, each worth what setLimit made a minute last.
func (r *rig) setTimeout(minutes int) {
	cfg := r.copyConfig()
	cfg.Settings.TimeoutMinutes = minutes
	r.setConfig(cfg)
}

// setRoleModel changes the model a role runs. The roles of a configuration are
// one map that every copy shares, so the copy is made here.
func (r *rig) setRoleModel(role, model string) {
	r.t.Helper()
	cfg := r.copyConfig()
	roles := make(map[string]RoleConfig, len(cfg.Settings.Roles))
	for name, row := range cfg.Settings.Roles {
		roles[name] = row
	}
	row, ok := roles[role]
	if !ok {
		r.t.Fatalf("no role %q in the configuration", role)
	}
	row.Model = model
	roles[role] = row
	cfg.Settings.Roles = roles
	r.setConfig(cfg)
}

// request is what submit would queue, without queueing it.
func (r *rig) request(role, message string, opts ...func(*Request)) Request {
	r.seq++
	req := Request{
		DelegationID: r.id,
		Role:         role,
		Message:      message,
		RequestID:    fmt.Sprintf("req-%d", r.seq),
	}
	for _, opt := range opts {
		opt(&req)
	}
	req.Message = wellFormed(req)
	return req
}

// waitPrompt waits until a role was sent its n-th task prompt.
func (r *rig) waitPrompt(role string, n int) {
	r.waitFor(fmt.Sprintf("%s to be asked %d times", role, n), func() bool {
		return len(r.prompts(role)) >= n
	})
}

// gitOutput runs git in a directory the way a terminal of a round does.
func (r *rig) git(dir string, args ...string) (string, error) {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// runFile is the path of a side file of a round's record: ".prompt.md" for
// what was sent to the model, ".final.md" for the whole answer.
func (r *rig) runFile(n int, role, suffix string) string {
	return strings.TrimSuffix(r.store.RunPath(r.id, n, role), ".json") + suffix
}

// asks is every permission request the policy saw, with the preset each one
// was decided under, in order.
func (d *fakeDecider) asks() []askedPermission {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]askedPermission(nil), d.asked...)
}

// lastContext is the workspace and the preset the last decision was asked with.
func (d *fakeDecider) lastContext() (workspace, preset string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.workspace, d.preset
}

// processes returns the processes of a role with the given numbers.
func (r *rig) processes(role string, numbers ...int) []*fakeProcess {
	r.t.Helper()
	byNumber := map[int]*fakeProcess{}
	for _, p := range r.logs(role) {
		byNumber[p.n] = p
	}
	out := make([]*fakeProcess, len(numbers))
	for i, n := range numbers {
		p := byNumber[n]
		if p == nil {
			r.t.Fatalf("%s has no process %d", role, n)
		}
		out[i] = p
	}
	return out
}

// logEvent is the first event of a kind in the logs of a role, and the number
// of the process that logged it.
func (r *rig) logEvent(role, ev string) (*fakeEvent, int) {
	for _, p := range r.logs(role) {
		if found := find(p.events, ev); found != nil {
			return found, p.n
		}
	}
	return nil, 0
}

func strPtr(s string) *string { return &s }

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// sameList reports whether got is exactly want, in order.
func sameList(got []string, want ...string) bool {
	return reflect.DeepEqual(got, want)
}

// sameDenied reports whether got is exactly the pairs of command and reason.
func sameDenied(got []DeniedCommand, want ...DeniedCommand) bool {
	return reflect.DeepEqual(got, want)
}

// toJSON is what a caller of the bridge would read.
func toJSON(t *testing.T, v any) string {
	t.Helper()
	blob, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return string(blob)
}

// counted returns the events of a round that have a type.
func counted(events []Event, typ string) []Event {
	var out []Event
	for _, ev := range events {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}
