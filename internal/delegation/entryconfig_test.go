package delegation

// Tests of `delegate config` (ADR 0019): init's export and its refusal when
// the file is already there, show's provenance, and the command line's exit
// codes.

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// askConfig sends a config command to the entry and decodes its result.
func askConfig(t *testing.T, e *Entry, action, cwd string) (ConfigResult, string) {
	t.Helper()
	c := dialEntry(t, e)
	req := request(CmdConfig, "req-config-"+action, "")
	req.ConfigAction = action
	req.Cwd = cwd
	blob := c.ask(req)
	var res ConfigResult
	decode(t, blob, &res)
	return res, string(blob)
}

// TestConfigInitWritesTheFile: init exports the effective configuration with
// every field written; read back through the strict reader it is the cloud
// card the rig runs on, and the file holds no profile id, no env, nothing
// of a profile's content.
func TestConfigInitWritesTheFile(t *testing.T) {
	er := newEntryRig(t)

	res, raw := askConfig(t, er.entry, ConfigActionInit, er.repo)
	if res.Status != "ok" {
		t.Fatalf("init refused: %q; raw: %s", res.Reason, raw)
	}
	path := LocalConfigPath(er.repo)
	if res.Path != path {
		t.Errorf("path %q, want %q", res.Path, path)
	}
	file, err := ReadLocalFile(er.repo)
	if err != nil {
		t.Fatalf("the exported file does not read back: %v", err)
	}
	if file.Version != 1 {
		t.Errorf("version %d, want 1", file.Version)
	}
	// Every field of the card is written.
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		lr, ok := file.Roles[role]
		if !ok {
			t.Errorf("role %s missing from the export", role)
			continue
		}
		if lr.Engine == nil || lr.Model == nil || lr.Identity == nil {
			t.Errorf("role %s is not written in full: %+v", role, lr)
		}
	}
	if file.TimeoutMinutes == nil || file.ImplementerPermission == nil || file.InstallCommand == nil || file.GateEnabled == nil {
		t.Errorf("top-level fields are not written in full: %+v", file)
	}
	if file.Templates == nil || file.Templates.Task == nil || file.Templates.Review == nil || file.Templates.Acceptance == nil {
		t.Errorf("templates are not written in full: %+v", file.Templates)
	}
	// The values are the cloud card's.
	want := validSettings()
	if got := *file.Roles[RoleReviewer].Model; got != want.Roles[RoleReviewer].Model {
		t.Errorf("reviewer model %q, want the card's %q", got, want.Roles[RoleReviewer].Model)
	}
	if *file.TimeoutMinutes != want.TimeoutMinutes {
		t.Errorf("timeoutMinutes %d, want %d", *file.TimeoutMinutes, want.TimeoutMinutes)
	}
	// A profile identity is the name alone — of the profiles the cloud sent.
	if got := file.Roles[RoleReviewer].Identity; got.Kind != IdentityProfile || got.Name != "Claude 评审" {
		t.Errorf("reviewer identity %+v, want a profile of the name the cloud carries", got)
	}
	// The whole file carries no profile id, no variable name, no value.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, banned := range []string{"profileId", "env", "API_KEY", "TOKEN", profileReviewer, profileImplementer, profileAcceptor, profileCommander} {
		if strings.Contains(text, banned) {
			t.Errorf("the exported file carries %q", banned)
		}
	}
	for _, secret := range secretValues {
		if strings.Contains(text, secret) {
			t.Errorf("the exported file carries a credential value")
		}
	}
	assertNoSecret(t, raw, res.Text)
}

// TestConfigInitRefusesAnInvalidCloudCard: a card this bridge would reject
// is never exported as a file that would then reject every command. The
// refusal is marked as a settings problem, so the command line exits with 2.
func TestConfigInitRefusesAnInvalidCloudCard(t *testing.T) {
	er := newEntryRig(t)
	cfg := er.copyConfig()
	cfg.Settings.TimeoutMinutes = 0
	er.setConfig(cfg)

	res, raw := askConfig(t, er.entry, ConfigActionInit, er.repo)
	if res.Status != StatusRefused || !res.SettingsProblem {
		t.Fatalf("res = %+v, want a refusal marked as a settings problem; raw: %s", res, raw)
	}
	for _, want := range []string{"云端委托卡本身", "timeoutMinutes"} {
		if !strings.Contains(res.Reason, want) {
			t.Errorf("reason %q does not carry %q", res.Reason, want)
		}
	}
	if _, err := os.Stat(LocalConfigPath(er.repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the invalid cloud card still wrote a file: stat err %v", err)
	}
}

// TestPrintConfigExitsTwoForASettingsProblem: the command line treats init's
// settings-problem refusal as usage, with exit code 2.
func TestPrintConfigExitsTwoForASettingsProblem(t *testing.T) {
	res := ConfigResult{Command: CmdConfig, Action: ConfigActionInit, Status: StatusRefused, SettingsProblem: true, Reason: "云端委托卡本身的配置有问题"}
	blob, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	fail := func(code int, format string, args ...any) error {
		return &ExitError{Code: code, Message: format}
	}
	err = printConfig(Call{Command: CmdConfig, ConfigAction: ConfigActionInit}, blob, &out, fail)
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != ExitUsage {
		t.Fatalf("err %v, want exit code %d", err, ExitUsage)
	}
}

// TestConfigInitRefusesWhenTheFileExists: a second export is refused, the
// answer marks exists, and the file's bytes are exactly what they were.
func TestConfigInitRefusesWhenTheFileExists(t *testing.T) {
	er := newEntryRig(t)
	path := writeLocal(t, er.repo, `{"version":1,"roles":{"reviewer":{"model":"mine"}}}`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	res, _ := askConfig(t, er.entry, ConfigActionInit, er.repo)
	if res.Status != StatusRefused || !res.Exists {
		t.Fatalf("res = %+v, want a refusal marked exists", res)
	}
	if !strings.Contains(res.Reason, path) || !strings.Contains(res.Reason, "改名或移走") {
		t.Errorf("reason %q does not say the path and what to do", res.Reason)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("the file changed though the export was refused")
	}
}

// TestPrintConfigExitsTwoWhenExists: the command line ends with exit code 2
// for a file already there.
func TestPrintConfigExitsTwoWhenExists(t *testing.T) {
	res := ConfigResult{Command: CmdConfig, Action: ConfigActionInit, Status: StatusRefused, Exists: true, Reason: "已经存在"}
	blob, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	fail := func(code int, format string, args ...any) error {
		return &ExitError{Code: code, Message: format}
	}
	err = printConfig(Call{Command: CmdConfig, ConfigAction: ConfigActionInit}, blob, &out, fail)
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != ExitUsage {
		t.Fatalf("err %v, want exit code %d", err, ExitUsage)
	}
}

// TestConfigShowTellsTheProvenance: show says the source, the file's path
// and which fields the file takes over.
func TestConfigShowTellsTheProvenance(t *testing.T) {
	er := newEntryRig(t)
	writeLocal(t, er.repo, `{"version":1,"roles":{"reviewer":{"model":"file-model"}},"timeoutMinutes":45}`)

	res, raw := askConfig(t, er.entry, ConfigActionShow, er.repo)
	if res.Status != "ok" {
		t.Fatalf("show refused: %q; raw: %s", res.Reason, raw)
	}
	if res.Source != ConfigSourceLocalFile {
		t.Errorf("source %q, want %q", res.Source, ConfigSourceLocalFile)
	}
	if res.Path != LocalConfigPath(er.repo) {
		t.Errorf("path %q, want the file's", res.Path)
	}
	var reviewer *ConfigRoleShow
	for i := range res.Roles {
		if res.Roles[i].Role == RoleReviewer {
			reviewer = &res.Roles[i]
		}
	}
	if reviewer == nil {
		t.Fatalf("no reviewer row in %+v", res.Roles)
	}
	if reviewer.Model != "file-model" {
		t.Errorf("reviewer model %q, want the file's", reviewer.Model)
	}
	if len(reviewer.FromFile) != 1 || reviewer.FromFile[0] != "model" {
		t.Errorf("reviewer fromFile %v, want [model]", reviewer.FromFile)
	}
	for _, field := range []string{"engine", "identity"} {
		found := false
		for _, got := range reviewer.FromCloud {
			found = found || got == field
		}
		if !found {
			t.Errorf("reviewer %s not marked from the cloud: %v", field, reviewer.FromCloud)
		}
	}
	if len(res.TopFromFile) != 1 || res.TopFromFile[0] != "timeoutMinutes" {
		t.Errorf("topFromFile %v, want [timeoutMinutes]", res.TopFromFile)
	}
	if !strings.Contains(res.Text, "本地文件") {
		t.Errorf("the human text does not name the source: %q", res.Text)
	}
}

// TestConfigShowWithoutFileIsTheCloudCard: without a file, show is the card.
func TestConfigShowWithoutFileIsTheCloudCard(t *testing.T) {
	er := newEntryRig(t)
	cfg := validConfig()
	cfg.Source = "project"
	er.setConfig(cfg)

	res, raw := askConfig(t, er.entry, ConfigActionShow, er.repo)
	if res.Status != "ok" {
		t.Fatalf("show refused: %q; raw: %s", res.Reason, raw)
	}
	if res.Source != "project" {
		t.Errorf("source %q, want project", res.Source)
	}
	if res.Path != "" {
		t.Errorf("path %q, want empty without a file", res.Path)
	}
	for _, role := range res.Roles {
		if len(role.FromFile) != 0 {
			t.Errorf("%s has fields from a file that does not exist: %v", role.Role, role.FromFile)
		}
	}
}

// TestConfigShowRefusesOnBrokenFile: show never falls back in silence.
func TestConfigShowRefusesOnBrokenFile(t *testing.T) {
	er := newEntryRig(t)
	writeLocal(t, er.repo, `{"version":1,"foo":1}`)

	res, _ := askConfig(t, er.entry, ConfigActionShow, er.repo)
	if res.Status != StatusRefused {
		t.Fatalf("status %q, want refused", res.Status)
	}
	if !strings.Contains(res.Reason, `未知字段 "foo"`) {
		t.Errorf("reason %q does not name the field", res.Reason)
	}
}

// TestConfigInitRoundTripsIntoRounds: a file written by init takes over —
// the rounds after it are marked local-file once the cloud answers the
// profile names the file selects, and nothing of the profile values reaches
// them. (A cloud before the namedProfiles contract refuses such rounds, as
// ADR 0019 says it must.)
func TestConfigInitRoundTripsIntoRounds(t *testing.T) {
	er := newEntryRig(t)
	res, raw := askConfig(t, er.entry, ConfigActionInit, er.repo)
	if res.Status != "ok" {
		t.Fatalf("init refused: %q; raw: %s", res.Reason, raw)
	}
	// The cloud of the contract: the names the export wrote resolve in
	// namedProfiles.
	cfg := validConfig()
	cfg.NamedProfiles = map[string]Profile{}
	for role, p := range cfg.Profiles {
		if p.Name != "" {
			cfg.NamedProfiles[p.Name] = cfg.Profiles[role]
		}
	}
	er.setConfig(cfg)

	quickReview(er.rig)
	out := er.rig.wait(mtSubmit(t, er.rig.m, er.rig.request(RoleReviewer, "查一下")))
	assertStatus(t, out, StatusCompleted)
	if out.ConfigSource != ConfigSourceLocalFile {
		t.Errorf("configSource %q, want %q after the export", out.ConfigSource, ConfigSourceLocalFile)
	}
	assertNoSecret(t, raw, out.Reason)
}
