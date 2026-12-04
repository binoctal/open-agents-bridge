package claudecode

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// withLogin makes dir hold a login whose access token expires at expires,
// and pins the clock of the expiry check.
func withLogin(t *testing.T, dir string, expires time.Time) {
	t.Helper()
	body := `{"claudeAiOauth":{"accessToken":"sk-ant-oat-test","refreshToken":"sk-ant-ort-never","expiresAt":` +
		strconv.FormatInt(expires.UnixMilli(), 10) + `}}`
	writeJSON(t, filepath.Join(dir, ".credentials.json"), body)
	previous := hostLoginNow
	hostLoginNow = func() time.Time { return loginNow }
	t.Cleanup(func() { hostLoginNow = previous })
}

var loginNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func TestHostLoginVarsCarriesOnlyTheAccessToken(t *testing.T) {
	dir := t.TempDir()
	withLogin(t, dir, loginNow.Add(3*time.Hour))
	e := New(WithGlobalConfigDir(dir))

	vars, problem := e.HostLoginVars(nil, 65*time.Minute)
	if problem != "" || len(vars) != 1 || vars[envOAuthToken] != "sk-ant-oat-test" {
		t.Fatalf("vars = %v, problem = %q, want the access token alone", vars, problem)
	}
	for _, v := range vars {
		if strings.Contains(v, "ort") {
			t.Fatal("the refresh token must never leave the login")
		}
	}
}

func TestHostLoginVarsIsNotWantedWhenTheGlobalSettingsNameAPlatform(t *testing.T) {
	dir := t.TempDir()
	withLogin(t, dir, loginNow.Add(3*time.Hour))
	e := New(WithGlobalConfigDir(dir))
	snap := []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://glm.example.invalid","ANTHROPIC_AUTH_TOKEN":"k"}}`)
	if vars, problem := e.HostLoginVars(snap, time.Hour); vars != nil || problem != "" {
		t.Fatalf("vars = %v, problem = %q, want neither", vars, problem)
	}
}

func TestHostLoginVarsRefusesATokenThatWouldNotLastTheRound(t *testing.T) {
	dir := t.TempDir()
	withLogin(t, dir, loginNow.Add(20*time.Minute))
	e := New(WithGlobalConfigDir(dir))
	vars, problem := e.HostLoginVars(nil, 65*time.Minute)
	if vars != nil || !strings.Contains(problem, "只剩 20 分钟") || !strings.Contains(problem, "65 分钟") {
		t.Fatalf("vars = %v, problem = %q", vars, problem)
	}
	// Already expired: never a negative count.
	withLogin(t, dir, loginNow.Add(-time.Hour))
	if _, problem := e.HostLoginVars(nil, time.Minute); !strings.Contains(problem, "只剩 0 分钟") {
		t.Fatalf("expired: %q", problem)
	}
}

func TestHostLoginVarsWithoutALogin(t *testing.T) {
	dir := t.TempDir()
	e := New(WithGlobalConfigDir(dir))
	if vars, problem := e.HostLoginVars(nil, time.Minute); vars != nil || !strings.Contains(problem, "/login") {
		t.Fatalf("no file: %v %q", vars, problem)
	}
	writeJSON(t, filepath.Join(dir, ".credentials.json"), `{"claudeAiOauth":{"accessToken":"  "}}`)
	if vars, problem := e.HostLoginVars(nil, time.Minute); vars != nil || problem == "" {
		t.Fatalf("empty token: %v %q", vars, problem)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	if vars, problem := e.HostLoginVars(nil, time.Minute); vars != nil || problem == "" {
		t.Fatalf("torn file: %v %q", vars, problem)
	}
}

func TestLocalSourceProblemGlobalAcceptsTheHostLogin(t *testing.T) {
	dir := t.TempDir()
	e := New(WithGlobalConfigDir(dir))
	ws := t.TempDir()
	if p := e.LocalSourceProblem(engine.SourceGlobal, ws, nil); !strings.Contains(p, "/login") {
		t.Fatalf("no platform, no login: %q", p)
	}
	withLogin(t, dir, loginNow.Add(time.Hour))
	if p := e.LocalSourceProblem(engine.SourceGlobal, ws, []byte(`{"model":"claude-haiku-5-5"}`)); p != "" {
		t.Fatalf("global settings with a model only, on a login: %q", p)
	}
}

func TestAnAliasIsPinnedInTheMainVariableAlone(t *testing.T) {
	e := New()
	for _, alias := range []string{"sonnet", "Haiku", "opus[1m]", "fable"} {
		got := e.LaunchEnv(engine.LaunchInput{Model: alias})
		if got["ANTHROPIC_MODEL"] != alias {
			t.Errorf("%s: ANTHROPIC_MODEL = %q", alias, got["ANTHROPIC_MODEL"])
		}
		for _, k := range modelPins[1:] {
			if _, ok := got[k]; ok {
				t.Errorf("%s: %s set; an alias resolves through it and must not be written there", alias, k)
			}
		}
		if problem := (engineCheck{}).launch(alias, got); problem != "" {
			t.Errorf("%s: %s", alias, problem)
		}
		overlay := e.SessionSettings(alias)
		env := overlay["env"].(map[string]any)
		if len(env) != 1 || env["ANTHROPIC_MODEL"] != alias || overlay["model"] != alias {
			t.Errorf("%s: overlay = %v", alias, overlay)
		}
		cfg := t.TempDir()
		if err := e.PrepareLocalConfig(engine.SourceProject, cfg, nil, alias); err != nil {
			t.Fatal(err)
		}
		if env := readDoc(t, filepath.Join(cfg, "settings.json"))["env"].(map[string]any); len(env) != 1 {
			t.Errorf("%s: private settings env = %v", alias, env)
		}
	}
	// A full name still goes into every pin.
	got := e.LaunchEnv(engine.LaunchInput{Model: "claude-sonnet-5-5"})
	for _, k := range modelPins {
		if got[k] != "claude-sonnet-5-5" {
			t.Errorf("full name: %s = %q", k, got[k])
		}
	}
}

// engineCheck mirrors delegation.CheckLaunchEnv, which this package cannot
// import: some variable of the launch env must hold the configured model.
type engineCheck struct{}

func (engineCheck) launch(model string, env map[string]string) string {
	for _, v := range env {
		if v == model {
			return ""
		}
	}
	return "no variable holds " + model
}
