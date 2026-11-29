package delegation

import (
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

type testingT interface {
	Helper()
	TempDir() string
}

// Profile ids of the test config.
const (
	profileCommander   = "pc"
	profileImplementer = "p1"
	profileReviewer    = "p2"
	profileAcceptor    = "p3"
)

// secretValues are the credentials of the test config: nothing meant for a
// user or written to a record may carry one.
var secretValues = []string{"secret-implementer-key", "secret-reviewer-token", "secret-acceptor-key", "secret-commander-key"}

// validSettings is a settings block the bridge accepts as it is.
func validSettings() Settings {
	return Settings{
		Roles: map[string]RoleConfig{
			RoleCommander:   {Engine: fakeEngineID, Identity: Identity{Kind: IdentityHostLogin}, Model: "big"},
			RoleImplementer: {Engine: fakeEngineID, Identity: Identity{Kind: IdentityProfile, ProfileID: profileImplementer}, Model: "glm-x"},
			RoleReviewer:    {Engine: fakeEngineID, Identity: Identity{Kind: IdentityProfile, ProfileID: profileReviewer}, Model: "opus"},
			RoleAcceptor:    {Engine: fakeEngineID, Identity: Identity{Kind: IdentityProfile, ProfileID: profileAcceptor}, Model: "sonnet"},
		},
		TimeoutMinutes:        30,
		ImplementerPermission: PresetStandard,
		InstallCommand:        "npm install",
		Templates: Templates{
			Task:       "任务：{{message}}",
			Review:     "评审：{{message}}",
			Acceptance: "验收：{{message}}",
		},
	}
}

// validConfig is a config every role of which may run. The executor sits on a
// third-party platform, the others on the engine's own. The cloud sends the
// profiles keyed by role.
func validConfig() *Config {
	return &Config{
		Settings: validSettings(),
		Profiles: map[string]Profile{
			RoleImplementer: {ID: profileImplementer, Name: "GLM", Env: map[string]string{fakeAPIKey: secretValues[0], fakeBaseURL: fakeThirdParty}},
			RoleReviewer:    {ID: profileReviewer, Name: "Claude 评审", Env: map[string]string{fakeAuthToken: secretValues[1]}},
			RoleAcceptor:    {ID: profileAcceptor, Name: "Claude 验收", Env: map[string]string{fakeAPIKey: secretValues[2]}},
			RoleCommander:   {ID: profileCommander, Name: "指挥", Env: map[string]string{fakeAPIKey: secretValues[3]}},
		},
	}
}

// cleanEnv is a bridge process environment that carries no identity.
func cleanEnv() []string { return []string{"PATH=/usr/bin:/bin", "HOME=/home/nobody", "LANG=C.UTF-8"} }

// registryOf builds the engine registry of a test.
func registryOf(eng engine.Engine) map[string]engine.Engine {
	return map[string]engine.Engine{eng.ID(): eng}
}

// assertNoSecret fails when a text meant for the user carries a credential.
func assertNoSecret(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		for _, v := range secretValues {
			if strings.Contains(text, v) {
				t.Fatalf("a text carries a credential value: %q", text)
			}
		}
	}
}
