package delegation

import (
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// hostLoginFake is an engine with local sources whose global source may run
// on this machine's login.
type hostLoginFake struct {
	*localFake
	vars    map[string]string
	problem string
	need    time.Duration
}

func (h *hostLoginFake) HostLoginVars(_ []byte, need time.Duration) (map[string]string, string) {
	h.need = need
	return h.vars, h.problem
}

var _ engine.HostLogin = (*hostLoginFake)(nil)

func hostLoginRunner(t *testing.T, eng engine.Engine) *runner {
	t.Helper()
	cfg := validConfig()
	cfg.Settings = withSource(cfg.Settings, RoleReviewer, IdentityGlobal, "claude-sonnet-5-5")
	return &runner{
		m:   &Manager{opt: Options{Store: NewStore(t.TempDir())}},
		req: Request{Role: RoleReviewer},
		d:   Delegation{ID: "dl-abc123", Workspace: t.TempDir()},
		cfg: cfg,
		eng: eng,
	}
}

func refusalOf(f func()) (reason string) {
	defer func() {
		if a, ok := recover().(abort); ok && a.status == StatusRefused {
			reason = a.reason
		}
	}()
	f()
	return ""
}

func TestAGlobalRoleOnTheHostLoginLaunchesAsAProfileDoes(t *testing.T) {
	eng := &hostLoginFake{localFake: &localFake{fakeEngine: newFakeEngine(t)},
		vars: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat-secret-0123456789"}}
	r := hostLoginRunner(t, eng)

	if reason := refusalOf(func() { r.loadLocalSource(IdentityGlobal) }); reason != "" {
		t.Fatalf("refused: %s", reason)
	}
	if !r.hostLogin || r.prof.Env["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat-secret-0123456789" {
		t.Fatalf("runner = hostLogin %v, profile %+v", r.hostLogin, r.prof)
	}
	// The token beats the project's files only with the managed switch, which
	// the launch env sets for a profile, not for a local source.
	if r.source != IdentityGlobal || r.launchSource() != "" {
		t.Fatalf("source %q, launch source %q", r.source, r.launchSource())
	}
	want := time.Duration(r.cfg.Settings.TimeoutMinutes)*timeoutUnit + hostLoginMargin
	if eng.need != want {
		t.Fatalf("need = %v, want the round's limit and the margin, %v", eng.need, want)
	}
	// The token joins the values that never reach a file.
	hidden := strings.Join(r.m.opt.Store.HiddenValues(), "\n")
	if !strings.Contains(hidden, "sk-ant-oat-secret-0123456789") {
		t.Fatalf("the token is not among the hidden values: %q", hidden)
	}
}

func TestAGlobalRoleWhoseLoginCannotLastIsRefused(t *testing.T) {
	eng := &hostLoginFake{localFake: &localFake{fakeEngine: newFakeEngine(t)}, problem: "本机登录的访问令牌只剩 3 分钟"}
	r := hostLoginRunner(t, eng)
	reason := refusalOf(func() { r.loadLocalSource(IdentityGlobal) })
	if !strings.Contains(reason, "评审") || !strings.Contains(reason, "只剩 3 分钟") {
		t.Fatalf("reason = %q", reason)
	}
}

func TestAGlobalRoleWithAPlatformOfItsOwnKeepsTheLocalSource(t *testing.T) {
	eng := &hostLoginFake{localFake: &localFake{fakeEngine: newFakeEngine(t)}}
	r := hostLoginRunner(t, eng)
	if reason := refusalOf(func() { r.loadLocalSource(IdentityGlobal) }); reason != "" {
		t.Fatalf("refused: %s", reason)
	}
	if r.hostLogin || r.launchSource() != IdentityGlobal {
		t.Fatalf("hostLogin %v, launch source %q", r.hostLogin, r.launchSource())
	}
	// The project source never asks for the login.
	eng.need = 0
	r = hostLoginRunner(t, eng)
	if reason := refusalOf(func() { r.loadLocalSource(IdentityProject) }); reason != "" || eng.need != 0 || r.hostLogin {
		t.Fatalf("project source: %q need %v hostLogin %v", reason, eng.need, r.hostLogin)
	}
}
