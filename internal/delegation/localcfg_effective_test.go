package delegation

// Tests of the local configuration file's takeover (ADR 0019): the merge
// with the cloud card, the refusal semantics, the hot reload and the named
// profiles. The file format itself is tested in localcfg_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeLocal puts a local delegation configuration file into the repository.
func writeLocal(t *testing.T, repo, content string) string {
	t.Helper()
	dir := filepath.Join(repo, ".open-agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "delegation.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// quickReview lets the reviewer's rounds end at once with a short answer.
func quickReview(r *rig) {
	r.plan(RoleReviewer, plans(script("查", "text 查完了")))
}

// TestLocalFileTakesOverFieldByField: a file naming only the reviewer's
// model runs the reviewer's round on the file's model while every other
// role keeps the cloud card's row, and the round is marked local-file.
func TestLocalFileTakesOverFieldByField(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"model":"file-reviewer-model"}}}`)

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	if res.ConfigSource != ConfigSourceLocalFile {
		t.Errorf("result configSource %q, want %q", res.ConfigSource, ConfigSourceLocalFile)
	}
	run := r.run(1)
	if run.ConfiguredModel != "file-reviewer-model" {
		t.Errorf("reviewer ran on model %q, want the file's", run.ConfiguredModel)
	}
	if run.ConfigSource != ConfigSourceLocalFile {
		t.Errorf("record configSource %q, want %q", run.ConfigSource, ConfigSourceLocalFile)
	}
	// The rows the file does not touch are still the cloud card's: the pin
	// of the round keeps the acceptor's cloud model.
	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	row, _ := d.Pinned.Settings.Role(RoleAcceptor)
	if row.Model != "sonnet" {
		t.Errorf("acceptor model in the pinned card %q, want the cloud card's sonnet", row.Model)
	}
	if d.Pinned.Source != ConfigSourceLocalFile {
		t.Errorf("pinned source %q, want %q", d.Pinned.Source, ConfigSourceLocalFile)
	}
}

// TestBrokenLocalFileRefusesRound: a file that does not validate refuses the
// round; the reason carries the file's absolute path and the field at fault,
// and no process of the engine ever started.
func TestBrokenLocalFileRefusesRound(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	path := writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"timeoutMinutes":9999}}}`)

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusRefused)
	if !strings.Contains(res.Reason, path) {
		t.Errorf("reason %q does not carry the file's path %q", res.Reason, path)
	}
	if !strings.Contains(res.Reason, "roles.reviewer.timeoutMinutes") {
		t.Errorf("reason %q does not name the field", res.Reason)
	}
	if got := r.count(RoleReviewer); got != 0 {
		t.Errorf("%d processes of the reviewer started, want none", got)
	}
	// The file's values never echo: 9999 is the offending one.
	if strings.Contains(res.Reason, "9999") {
		t.Errorf("reason %q echoes the file's value", res.Reason)
	}
}

// TestLocalFileHotReload: the file is read again every round, so a change
// between two rounds is in effect in the second.
func TestLocalFileHotReload(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"model":"first-model"}}}`)

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	if got := r.run(1).ConfiguredModel; got != "first-model" {
		t.Fatalf("round 1 ran on %q, want first-model", got)
	}

	writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"model":"second-model"}}}`)
	res = r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	if got := r.run(2).ConfiguredModel; got != "second-model" {
		t.Errorf("round 2 ran on %q, want second-model — the file is re-read every round", got)
	}
}

// TestNamedProfileResolves: a profile identity of the file is a name; the
// pull is asked for it and the cloud's namedProfiles answer carries the
// plaintext.
func TestNamedProfileResolves(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"identity":{"kind":"profile","name":"档案甲"}}}}`)
	cfg := validConfig()
	cfg.NamedProfiles = map[string]Profile{
		"档案甲": {ID: "p-named", Name: "档案甲", Env: map[string]string{fakeAuthToken: secretValues[1]}},
	}
	r.setConfig(cfg)

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	r.cfgMu.Lock()
	names := append([][]string{}, r.pulledNames...)
	r.cfgMu.Unlock()
	found := false
	for _, one := range names {
		for _, name := range one {
			if name == "档案甲" {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("no pull asked for the profile name 档案甲: %v", names)
	}
}

// TestNamedProfileMissingRefuses: a name the cloud's answer does not carry
// refuses the round with the guidance, and no process starts.
func TestNamedProfileMissingRefuses(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"identity":{"kind":"profile","name":"档案乙"}}}}`)
	// The cloud answers with no namedProfiles at all, as one before the
	// contract would.
	r.setConfig(validConfig())

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusRefused)
	for _, want := range []string{"档案乙", "云端找不到", "建立同名档案", "project/global"} {
		if !strings.Contains(res.Reason, want) {
			t.Errorf("reason %q does not carry %q", res.Reason, want)
		}
	}
	if got := r.count(RoleReviewer); got != 0 {
		t.Errorf("%d processes of the reviewer started, want none", got)
	}
}

// TestNoProfileRoleAsksNoNames: without a profile identity in the file the
// pull carries no profileNames.
func TestNoProfileRoleAsksNoNames(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"model":"some-model"}}}`)

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	r.cfgMu.Lock()
	names := append([][]string{}, r.pulledNames...)
	r.cfgMu.Unlock()
	for _, one := range names {
		if len(one) != 0 {
			t.Errorf("a pull asked for profile names %v though the file selects none", one)
		}
	}
}

// TestNoFileKeepsCloudSource: without a file everything is as before — the
// round runs on the cloud card and the source is the card's.
func TestNoFileKeepsCloudSource(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	cfg := validConfig()
	cfg.Source = "project"
	r.setConfig(cfg)

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	if res.ConfigSource != "project" {
		t.Errorf("configSource %q, want the cloud card's project", res.ConfigSource)
	}
	if got := r.run(1).ConfiguredModel; got != "opus" {
		t.Errorf("reviewer ran on %q, want the cloud card's opus", got)
	}
}

// TestStatusReportsBrokenLocalFile: delegate status tells the user why the
// file cannot be used.
func TestStatusReportsBrokenLocalFile(t *testing.T) {
	er := newEntryRig(t)
	path := writeLocal(t, er.repo, `{"version":1,"foo":1}`)

	res, raw := askReadiness(t, er.entry, "q-local-file", func(req *EntryRequest) { req.Cwd = er.repo })
	if len(res.Problems) == 0 {
		t.Fatalf("no problem reported; raw: %s", raw)
	}
	var seen bool
	for _, p := range res.Problems {
		if strings.Contains(p.Message, path) && strings.Contains(p.Message, `未知字段 "foo"`) {
			seen = true
		}
	}
	if !seen {
		t.Errorf("no problem carries the file's path and field: %+v", res.Problems)
	}
}

// TestListReportsBrokenLocalFile: delegate list — which never pulls the
// cloud — still warns about a file that would refuse every round.
func TestListReportsBrokenLocalFile(t *testing.T) {
	er := newEntryRig(t)
	writeLocal(t, er.repo, `{"version":1,"foo":1}`)

	c := dialEntry(t, er.entry)
	req := request(CmdList, "q-list-local", "")
	req.Cwd = er.repo
	blob := c.ask(req)
	var res ListResult
	decode(t, blob, &res)
	if !strings.Contains(res.ConfigNotice, `未知字段 "foo"`) {
		t.Errorf("configNotice %q does not name the field", res.ConfigNotice)
	}
}

// TestPullConfigSendsProfileNames: the request path carries the names,
// comma-separated and URL-encoded; no names, no parameter.
func TestPullConfigSendsProfileNames(t *testing.T) {
	g := &fakeGetter{status: 200, body: []byte(goodConfigBody)}
	_, err := PullConfig(context.Background(), g, "proj", "档案 甲", "plain")
	if err != nil {
		t.Fatalf("PullConfig: %v", err)
	}
	if len(g.paths) != 1 {
		t.Fatalf("paths %v, want one", g.paths)
	}
	path := g.paths[0]
	if !strings.Contains(path, "profileNames=") {
		t.Fatalf("path %q has no profileNames", path)
	}
	if !strings.Contains(path, "%E6%A1%A3%E6%A1%88+%E7%94%B2,plain") {
		t.Errorf("path %q does not carry the encoded, comma-separated names", path)
	}
	if strings.Count(path, "profileNames=") != 1 {
		t.Errorf("path %q carries the parameter more than once", path)
	}

	g2 := &fakeGetter{status: 200, body: []byte(goodConfigBody)}
	if _, err := PullConfig(context.Background(), g2, "proj"); err != nil {
		t.Fatalf("PullConfig: %v", err)
	}
	if strings.Contains(g2.paths[0], "profileNames") {
		t.Errorf("path %q carries profileNames though no name was asked", g2.paths[0])
	}
}

// TestNamedProfileSecretNeverReachesFiles: a round whose identity came
// through a named profile of the file leaves no trace of the profile's
// values — not in the records, not in the result.
func TestNamedProfileSecretNeverReachesFiles(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	marker := "unique-marker-7f3d9a2b1c"
	writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"identity":{"kind":"profile","name":"标记档案"}}}}`)
	cfg := validConfig()
	cfg.NamedProfiles = map[string]Profile{
		"标记档案": {ID: "p-marker", Name: "标记档案", Env: map[string]string{fakeAuthToken: marker}},
	}
	r.setConfig(cfg)

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	blob, _ := json.Marshal(res)
	if strings.Contains(string(blob), marker) {
		t.Errorf("the result carries the marker")
	}
	err := filepath.Walk(r.store.Root(), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), marker) {
			t.Errorf("%s carries the marker", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// cacheCloudGateOnPull makes the rig's pull imitate the production bridge's
// old ordering: the cloud card's gate is cached before the caller overlays
// the local file. The effective-value write after the overlay must be what
// remains cached.
func cacheCloudGateOnPull(r *rig, rounds *Options, entry *EntryOptions) {
	pull := func(ctx context.Context, project string, profileNames ...string) (*Config, error) {
		cfg, err := r.pull(ctx, project, profileNames...)
		if err == nil && cfg != nil {
			_ = WriteGateEnabled(r.cfgDir, cfg.Settings.GateOn())
		}
		return cfg, err
	}
	rounds.PullConfig = pull
	entry.PullConfig = pull
}

// TestGateCacheStaysEffectiveAcrossCommands: the cloud card has the gate on
// and the file takes it over off. A round, status, open and config show each
// pull the card again; after every one of them the cache still says the
// effective value, never the cloud card's own.
func TestGateCacheStaysEffectiveAcrossCommands(t *testing.T) {
	er := newEntryRigWith(t, cacheCloudGateOnPull)
	r := er.rig
	quickReview(r)
	cfg := r.copyConfig()
	gateOn := true
	cfg.Settings.GateEnabled = &gateOn
	r.setConfig(cfg)
	writeLocal(t, r.repo, `{"version":1,"gateEnabled":false}`)

	assertCache := func(step string) {
		t.Helper()
		if GateEnabled(er.cfgDir) {
			t.Fatalf("gate cache after %s is on; want the file's effective off", step)
		}
	}

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	assertCache("round")

	askReadiness(t, er.entry, "gate-status", func(req *EntryRequest) { req.Cwd = er.repo })
	assertCache("status")

	open, _ := askOpen(t, er.entry, "gate-open", r.id)
	if open.Status != "ready" {
		t.Fatalf("open = %+v, want ready", open)
	}
	assertCache("open")

	shown, _ := askConfig(t, er.entry, ConfigActionShow, er.repo)
	if shown.Status != "ok" {
		t.Fatalf("config show = %+v, want ok", shown)
	}
	assertCache("config show")
}

// TestGateCacheIsCloudValueWithoutLocalOverride: with no file, and with a
// file that does not name gateEnabled, the cached value is the cloud card's.
// The cloud gate is off here so the setting's own default true cannot hide a
// missing write.
func TestGateCacheIsCloudValueWithoutLocalOverride(t *testing.T) {
	for _, tc := range []struct {
		name string
		file string
	}{
		{"no file", ""},
		{"file does not override the gate", `{"version":1,"roles":{"reviewer":{"model":"some-model"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			er := newEntryRigWith(t, cacheCloudGateOnPull)
			cfg := er.copyConfig()
			gateOff := false
			cfg.Settings.GateEnabled = &gateOff
			er.setConfig(cfg)
			if tc.file != "" {
				writeLocal(t, er.repo, tc.file)
			}

			askReadiness(t, er.entry, "gate-cloud", func(req *EntryRequest) { req.Cwd = er.repo })
			if GateEnabled(er.cfgDir) {
				t.Fatal("gate cache is on; want the cloud card's off")
			}
		})
	}
}

// TestRoundTracesARecordedLinkedWorktree: a delegation whose record names a
// linked worktree as its source repository still reads the local file of the
// main checkout — the same file requestRepoRoot and config init use.
func TestRoundTracesARecordedLinkedWorktree(t *testing.T) {
	r := newRig(t)
	quickReview(r)
	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	d.SourceRepo = r.tree.Path
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, r.repo, `{"version":1,"roles":{"reviewer":{"model":"main-checkout-model"}}}`)

	res := r.wait(mtSubmit(t, r.m, r.request(RoleReviewer, "查一下")))
	assertStatus(t, res, StatusCompleted)
	if got := r.run(1).ConfiguredModel; got != "main-checkout-model" {
		t.Fatalf("reviewer ran on %q, want the model of the main checkout's file", got)
	}
}

// TestPullEffectiveConfigNilConfig: a pull that answers nil, nil is an
// error, never a panic.
func TestPullEffectiveConfigNilConfig(t *testing.T) {
	_, _, _, err := pullEffectiveConfig(context.Background(), func(context.Context, string, ...string) (*Config, error) {
		return nil, nil
	}, "proj", "")
	if err == nil {
		t.Fatal("no error for a nil config")
	}
}

// TestPullEffectiveConfigNoFilePassesCloudThrough: without a file the cloud
// config is the effective one, marked with its own source.
func TestPullEffectiveConfigNoFilePassesCloudThrough(t *testing.T) {
	cfg := validConfig()
	cfg.Source = "account"
	got, file, path, err := pullEffectiveConfig(context.Background(), func(context.Context, string, ...string) (*Config, error) {
		return cfg, nil
	}, "proj", t.TempDir())
	if err != nil {
		t.Fatalf("pullEffectiveConfig: %v", err)
	}
	if file != nil || path != "" {
		t.Errorf("file %v path %q, want none", file, path)
	}
	if got.ConfigSource != "account" {
		t.Errorf("configSource %q, want account", got.ConfigSource)
	}
	if got.LocalFile != "" {
		t.Errorf("localFile %q, want empty", got.LocalFile)
	}
}

// TestPullEffectiveConfigCloudErrorWins: a cloud error is the error, file or
// no file.
func TestPullEffectiveConfigCloudErrorWins(t *testing.T) {
	cloud := &ConfigError{Kind: ErrUnreachable, Message: "no cloud"}
	_, _, _, err := pullEffectiveConfig(context.Background(), func(context.Context, string, ...string) (*Config, error) {
		return nil, cloud
	}, "proj", t.TempDir())
	if !errors.Is(err, cloud) && err != cloud {
		t.Errorf("err %v, want the cloud's", err)
	}
}

// TestReadinessWithoutFileUnchanged is pinned by the existing readiness
// tests; here only the helper's contract: an invalid file errors before any
// cloud pull happens.
func TestInvalidFilePullsNothing(t *testing.T) {
	repo := t.TempDir()
	writeLocal(t, repo, `{"version":2}`)
	pulled := false
	_, _, _, err := pullEffectiveConfig(context.Background(), func(context.Context, string, ...string) (*Config, error) {
		pulled = true
		return validConfig(), nil
	}, "proj", repo)
	if err == nil {
		t.Fatal("no error for an invalid file")
	}
	if pulled {
		t.Error("the cloud was pulled though the file already refused")
	}
	var ce *ConfigError
	if !errors.As(err, &ce) || ce.Kind != ErrLocalFile {
		t.Errorf("err %v, want kind %q", err, ErrLocalFile)
	}
}

// TestPullConfigSendsIdentityOverrides: roles whose identity the file decides
// ride in the request; without any, the parameter is absent.
func TestPullConfigSendsIdentityOverrides(t *testing.T) {
	file := &LocalFile{Roles: map[string]LocalRole{
		RoleReviewer:    {Identity: &LocalIdentity{Kind: IdentityProject}},
		RoleImplementer: {},
	}}
	roles := LocalConfigIdentityRoles(file)
	if len(roles) != 1 || roles[0] != RoleReviewer {
		t.Fatalf("LocalConfigIdentityRoles = %v, want [reviewer]", roles)
	}
	g := &fakeGetter{status: 200, body: []byte(goodConfigBody)}
	if _, err := PullConfig(WithIdentityOverrides(context.Background(), roles), g, "proj"); err != nil {
		t.Fatalf("PullConfig: %v", err)
	}
	if !strings.Contains(g.paths[0], "identityOverrides=reviewer") {
		t.Errorf("path %q does not carry identityOverrides", g.paths[0])
	}
	g2 := &fakeGetter{status: 200, body: []byte(goodConfigBody)}
	if _, err := PullConfig(context.Background(), g2, "proj"); err != nil {
		t.Fatalf("PullConfig: %v", err)
	}
	if strings.Contains(g2.paths[0], "identityOverrides") {
		t.Errorf("path %q carries identityOverrides though none was set", g2.paths[0])
	}
	if got := LocalConfigIdentityRoles(nil); got != nil {
		t.Errorf("nil file gave %v", got)
	}
}
