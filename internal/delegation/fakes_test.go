package delegation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// The core is tested against a stand-in engine, so a test of the core never
// needs a real variable name: those live in the adapter, which has its own
// tests. The stand-in has the same shape — credentials, an interface address,
// a model pin, a platform switch — under other names.
const (
	fakeAPIKey    = "FAKE_API_KEY"
	fakeAuthToken = "FAKE_AUTH_TOKEN"
	fakeBaseURL   = "FAKE_BASE_URL"
	fakeModel     = "FAKE_MODEL"
	fakeOther     = "FAKE_USE_OTHER_PLATFORM"
	fakeManaged   = "FAKE_PROVIDER_MANAGED_BY_HOST"
	fakeConfigDir = "FAKE_CONFIG_DIR"
)

var fakeTainted = []string{fakeBaseURL, fakeAPIKey, fakeAuthToken, fakeModel, fakeOther, fakeManaged}

const (
	fakeEngineID   = "fake"
	fakeCLIType    = "replay"
	fakeOfficial   = "engine.invalid"
	fakeThirdParty = "https://gateway.example/api"
)

var fakeSuffix = regexp.MustCompile(`\s*\[[^\]]*\]\s*$`)

// fakeEngine is the stand-in engine of the core tests.
type fakeEngine struct {
	cliType     string
	managedPath string
	models      map[string][]string
	listErr     error
	listCalls   atomic.Int32
	mu          sync.Mutex
	asked       []string
}

func newFakeEngine(t testingT) *fakeEngine {
	t.Helper()
	return &fakeEngine{
		cliType:     fakeCLIType,
		managedPath: filepath.Join(t.TempDir(), "managed-settings.json"),
		models:      map[string][]string{},
	}
}

func (f *fakeEngine) ID() string      { return fakeEngineID }
func (f *fakeEngine) CLIType() string { return f.cliType }

func (f *fakeEngine) CredentialNames() []string {
	return []string{fakeAPIKey, fakeAuthToken}
}

func (f *fakeEngine) ManagedSettingsPaths() []string { return []string{f.managedPath} }

func (f *fakeEngine) PresetMode(preset string) (string, bool) {
	switch preset {
	case PresetStandard:
		return "default", true
	case PresetReadonly:
		// Read-only is the policy's decision, as it is for the real engine:
		// both presets run in the mode that asks before it acts.
		return "default", true
	}
	return "", false
}

func (f *fakeEngine) EngineModeID(permissionMode string) string {
	switch permissionMode {
	case "default", "plan":
		return permissionMode
	}
	return ""
}

func (f *fakeEngine) LaunchEnv(in engine.LaunchInput) map[string]string {
	out := map[string]string{}
	for k, v := range in.Profile.Vars {
		out[k] = v
	}
	out[fakeManaged] = "1"
	if in.ConfigDir != "" {
		out[fakeConfigDir] = in.ConfigDir
	}
	if in.Model != "" {
		out[fakeModel] = in.Model
	}
	return out
}

func (f *fakeEngine) ConfigDirFor(delegationDir, role string) string {
	return filepath.Join(delegationDir, "engine-config", role)
}

func (f *fakeEngine) ProfileProblem(p engine.Profile) engine.Problem {
	if p.Vars[fakeOther] != "" {
		return engine.Problem{Code: engine.OtherPlatform, Key: fakeOther}
	}
	if p.Vars[fakeAPIKey] != "" || p.Vars[fakeAuthToken] != "" {
		return engine.Problem{}
	}
	return engine.Problem{Code: engine.NoCredential}
}

func (f *fakeEngine) TaintedProcessEnv(env []string) []string {
	wanted := map[string]bool{}
	for _, n := range fakeTainted {
		wanted[n] = true
	}
	var out []string
	for _, kv := range env {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if wanted[name] {
			out = append(out, name)
		}
	}
	return out
}

func (f *fakeEngine) SanitizeMainSessionEnv(env []string) []string {
	bad := map[string]bool{}
	for _, n := range f.TaintedProcessEnv(env) {
		bad[n] = true
	}
	out := []string{}
	for _, kv := range env {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if !bad[name] {
			out = append(out, kv)
		}
	}
	return out
}

func (f *fakeEngine) TaintedManagedSettings() ([]string, bool) {
	data, err := os.ReadFile(f.managedPath)
	if err != nil {
		return nil, os.IsNotExist(err)
	}
	var doc struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false
	}
	var keys []string
	for k, v := range doc.Env {
		if v == "" {
			continue
		}
		for _, t := range fakeTainted {
			if t == k {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys, true
}

func (*fakeEngine) ProbesHostModels() bool { return false }

func (*fakeEngine) ModelFamily(string) (string, int, bool, bool) {
	return "", 0, false, false
}

func (f *fakeEngine) ModelMatches(configured, reported string) bool {
	want := strings.TrimSpace(fakeSuffix.ReplaceAllString(strings.TrimSpace(configured), ""))
	got := strings.TrimSpace(fakeSuffix.ReplaceAllString(strings.TrimSpace(reported), ""))
	if want == "" || got == "" {
		return false
	}
	if want == got {
		return true
	}
	return (want == "big" || want == "small") && strings.HasPrefix(got, "fake-"+want)
}

func (f *fakeEngine) CommanderHost(env []string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, fakeBaseURL+"=") {
			return hostOfFake(strings.TrimPrefix(kv, fakeBaseURL+"="))
		}
	}
	return ""
}

func (f *fakeEngine) CommanderModel(env []string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, fakeModel+"=") {
			return strings.TrimSpace(strings.TrimPrefix(kv, fakeModel+"="))
		}
	}
	return ""
}

func (f *fakeEngine) CommanderModelNames() []string { return []string{fakeModel} }

func (f *fakeEngine) UnresolvedCommanderAlias([]string) (string, string) { return "", "" }

func (f *fakeEngine) SessionID(env []string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, "FAKE_SESSION_ID=") {
			return strings.TrimPrefix(kv, "FAKE_SESSION_ID=")
		}
	}
	return ""
}

func (f *fakeEngine) ExecutorHost(p engine.Profile) string {
	return hostOfFake(p.Vars[fakeBaseURL])
}

func (f *fakeEngine) IsOfficialHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == fakeOfficial || strings.HasSuffix(host, "."+fakeOfficial)
}

func (f *fakeEngine) ListModels(ctx context.Context, p engine.Profile, transport http.RoundTripper) ([]string, error) {
	f.listCalls.Add(1)
	f.mu.Lock()
	f.asked = append(f.asked, p.ID)
	f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.models[p.ID], nil
}

func (f *fakeEngine) askedProfiles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

func (f *fakeEngine) SkillDir(workspace string) string {
	return filepath.Join(workspace, ".fake", "skills", "delegate-task")
}

func (f *fakeEngine) MainSessionCommand(model string) (string, []string) {
	if model == "" {
		return "fake-cli", nil
	}
	return "fake-cli", []string{"--model", model}
}

func hostOfFake(base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	if !strings.Contains(base, "://") {
		base = "//" + base
	}
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// errFakeList is what the stand-in reports when it has no list.
var errFakeList = errors.New("fake list unavailable")
