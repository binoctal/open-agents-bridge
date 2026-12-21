package delegation

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A round records which engine and which configuration source it ran with,
// without recording any credential value.
func TestRoundRecordsEngineAndIdentitySource(t *testing.T) {
	cases := []struct {
		name       string
		kind       string
		local      bool
		stripNames bool
		want       string
	}{
		{name: "profile", kind: IdentityProfile, want: "profile:GLM"},
		{name: "profile id fallback", kind: IdentityProfile, stripNames: true, want: "profile:" + profileImplementer},
		{name: "project", kind: IdentityProject, local: true, want: IdentityProject},
		{name: "global", kind: IdentityGlobal, local: true, want: IdentityGlobal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var r *rig
			if tc.local {
				r = newRig(t, func(r *rig, opt *Options) {
					opt.Engines = registryOf(&localFake{fakeEngine: r.eng})
				})
			} else {
				r = newRig(t)
			}
			cfg := r.copyConfig()
			settings := validSettings()
			row := settings.Roles[RoleImplementer]
			row.Identity.Kind = tc.kind
			if tc.kind == IdentityProfile {
				row.Identity.ProfileID = profileImplementer
			} else {
				row.Identity.ProfileID = ""
				row.Model = ""
			}
			settings.Roles[RoleImplementer] = row
			cfg.Settings = settings
			if tc.stripNames {
				prof := cfg.Profiles[RoleImplementer]
				prof.Name = ""
				cfg.Profiles[RoleImplementer] = prof
			}
			r.setConfig(cfg)
			r.plan(RoleImplementer, plans(script("probe", "text OK"), script("identity-round", "text done")))

			res := r.wait(r.submit(RoleImplementer, "identity-round"))
			assertStatus(t, res, StatusCompleted)
			run := r.run(1)
			if run.Engine != fakeEngineID || run.IdentitySource != tc.want {
				t.Fatalf("engine/identitySource = %q/%q, want %q/%q", run.Engine, run.IdentitySource, fakeEngineID, tc.want)
			}
			blob, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			// Usage has long had inputTokens/outputTokens fields, so the check
			// is about credential values, not the word "token" itself.
			assertNoSecret(t, string(blob))
		})
	}
}

// Records written before engine and identitySource existed still read, with
// both fields empty.
func TestStoreReadsRunWithoutEngineAndIdentitySource(t *testing.T) {
	store := NewStore(t.TempDir())
	id := "dl-abc123"
	dir := filepath.Join(store.Dir(id), "runs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := `{"schema":1,"delegationId":"dl-abc123","run":1,"role":"implementer","status":"completed","authKind":null,"elapsedMs":1,"limitMs":2,"finalMessage":"","finalMessageLength":0,"filesChanged":[],"filesChangedAbsolute":[],"filesChangedCount":0,"commandsDenied":[],"commandsDeniedCount":0,"finished":true}`
	if err := os.WriteFile(filepath.Join(dir, "1-implementer.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := store.LoadRun(id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if run.Engine != "" || run.IdentitySource != "" {
		t.Fatalf("old record fields = %q/%q, want both empty", run.Engine, run.IdentitySource)
	}
}
