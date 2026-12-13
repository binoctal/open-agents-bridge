package devin

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

func TestLaunchEnv(t *testing.T) {
	e := New()
	tests := []struct {
		name string
		in   engine.LaunchInput
		want map[string]string
	}{
		{"model is pinned",
			engine.LaunchInput{Model: "swe-2-1-high"},
			map[string]string{"DEVIN_MODEL": "swe-2-1-high"}},
		{"no model, no pin",
			engine.LaunchInput{},
			map[string]string{}},
		{"an alias is allowed",
			engine.LaunchInput{Model: "swe"},
			map[string]string{"DEVIN_MODEL": "swe"}},
		{"a profile cannot set the pins",
			engine.LaunchInput{
				Model:   "adaptive",
				Profile: engine.Profile{Vars: map[string]string{"DEVIN_PERMISSION_MODE": "dangerous", "DEVIN_MODEL": "x", "KEEP": "1"}},
			},
			map[string]string{"DEVIN_MODEL": "adaptive", "KEEP": "1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := e.LaunchEnv(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("LaunchEnv = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTaintedProcessEnvAndSanitize(t *testing.T) {
	e := New()
	env := []string{"PATH=/bin", "DEVIN_MODEL=opus", "HOME=/h", "DEVIN_PERMISSION_MODE=dangerous", "DEVIN_MODEL=again"}
	if got, want := e.TaintedProcessEnv(env), []string{"DEVIN_MODEL", "DEVIN_PERMISSION_MODE"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TaintedProcessEnv = %v, want %v", got, want)
	}
	if got, want := e.SanitizeMainSessionEnv(env), []string{"PATH=/bin", "HOME=/h"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("SanitizeMainSessionEnv = %v, want %v", got, want)
	}
	if got := e.TaintedProcessEnv([]string{"PATH=/bin"}); len(got) != 0 {
		t.Fatalf("a clean environment is tainted: %v", got)
	}
}

func TestIdentityAndModes(t *testing.T) {
	e := New()
	if e.ID() != "devin" || e.CLIType() != "devin" {
		t.Fatalf("id %q type %q", e.ID(), e.CLIType())
	}
	for _, preset := range []string{"standard", "readonly"} {
		if m, ok := e.PresetMode(preset); !ok || m != "default" {
			t.Fatalf("PresetMode(%s) = %q, %v", preset, m, ok)
		}
	}
	if _, ok := e.PresetMode("accept-all"); ok {
		t.Fatal("a mode that auto-approves must not exist")
	}
	for mode, want := range map[string]string{"default": "accept-edits", "plan": "plan", "accept-all": "", "bypass": ""} {
		if got := e.EngineModeID(mode); got != want {
			t.Fatalf("EngineModeID(%s) = %q, want %q", mode, got, want)
		}
	}
	if e.ProfileProblem(engine.Profile{ID: "p", Vars: map[string]string{"X": "y"}}).None() {
		t.Fatal("a cloud profile cannot carry the identity in v1")
	}
	if keys, ok := e.TaintedManagedSettings(); len(keys) != 0 || !ok {
		t.Fatalf("TaintedManagedSettings = %v, %v", keys, ok)
	}
}

func TestLocalSourceIsOnlyThisMachinesLogin(t *testing.T) {
	e := New()
	if p := e.LocalSourceProblem(engine.SourceGlobal, "/w", nil); p != "" {
		t.Fatalf("global refused: %s", p)
	}
	if p := e.LocalSourceProblem(engine.SourceProject, "/w", nil); p == "" {
		t.Fatal("the project source must be refused")
	}
	if snap, err := e.GlobalSnapshot(); snap != nil || err != nil {
		t.Fatalf("GlobalSnapshot = %v, %v", snap, err)
	}
	if st, rel, err := e.CopyLocalSettings("/src", "/w", false); st != "none" || rel != "" || err != nil {
		t.Fatalf("CopyLocalSettings = %q %q %v", st, rel, err)
	}
}

func TestModelMatches(t *testing.T) {
	e := New()
	tests := []struct {
		configured, reported string
		want                 bool
	}{
		{"swe-2-1-high", "swe-2-1-high", true},
		{"SWE-2-1", " swe-2-1 ", true},
		{"swe", "swe-2-1", true},
		{"opus", "claude-opus-4-8", true},
		{"swe-2-1", "swe-2-1-high", true},
		{"swe-2-1-high", "swe-2-1", false},
		{"swe", "sweet-1", false},
		{"", "swe", false},
		{"swe", "", false},
	}
	for _, tt := range tests {
		if got := e.ModelMatches(tt.configured, tt.reported); got != tt.want {
			t.Errorf("ModelMatches(%q, %q) = %v, want %v", tt.configured, tt.reported, got, tt.want)
		}
	}
}

func TestCommanderModelIsAlwaysEmpty(t *testing.T) {
	e := New()
	for _, env := range [][]string{nil, {"PATH=/bin"}, {"DEVIN_MODEL=swe-2-1", "ANTHROPIC_MODEL=glm-5.4"}} {
		if got := e.CommanderModel(env); got != "" {
			t.Errorf("CommanderModel(%v) = %q, want \"\"", env, got)
		}
	}
}

func TestMainSessionCommandAndHosts(t *testing.T) {
	e := New()
	if p, a := e.MainSessionCommand(""); p != "devin" || len(a) != 0 {
		t.Fatalf("no model: %q %v", p, a)
	}
	if p, a := e.MainSessionCommand("swe"); p != "devin" || !reflect.DeepEqual(a, []string{"--model", "swe"}) {
		t.Fatalf("model: %q %v", p, a)
	}
	for host, want := range map[string]bool{"api.devin.ai": true, "devin.ai": true, "server.codeium.com": true, "example.com": false, "notdevin.ai": false} {
		if got := e.IsOfficialHost(host); got != want {
			t.Errorf("IsOfficialHost(%s) = %v, want %v", host, got, want)
		}
	}
}

const sampleList = `{"families":[
 {"family_uid":"Adaptive","slug":"adaptive","aliases":[],"variants":[{"model_uid":"adaptive","label":"Adaptive","cost_summary":"$0.5 / 1M Input"}]},
 {"family_uid":"swe-2-1","slug":"swe-2.1","aliases":[],"variants":[
   {"model_uid":"swe-2-1-medium","label":"SWE-2.1 Medium","cost_tier":"Free"},
   {"model_uid":"swe-2-1","label":"SWE-2.1","cost_tier":"Free"},
   {"model_uid":"swe-2-1-high","label":"SWE-2.1 High","cost_tier":"Free"},
   {"model_uid":"swe-2-1","label":"duplicate"}]}]}`

func TestListModelsParsesFamiliesAndVariants(t *testing.T) {
	e := &Engine{runModels: func(context.Context) ([]byte, error) { return []byte(sampleList), nil }}
	got, err := e.ListModels(context.Background(), engine.Profile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"adaptive", "swe-2-1-medium", "swe-2-1", "swe-2-1-high"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ListModels = %v, want %v", got, want)
	}
}

func TestListModelsFailures(t *testing.T) {
	tests := []struct {
		name string
		run  func(context.Context) ([]byte, error)
	}{
		{"the command is not there", func(context.Context) ([]byte, error) { return nil, errors.New("devin is not installed") }},
		{"the output is not JSON", func(context.Context) ([]byte, error) { return []byte("not logged in"), nil }},
		{"the list is empty", func(context.Context) ([]byte, error) { return []byte(`{"families":[]}`), nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &Engine{runModels: tt.run}
			got, err := e.ListModels(context.Background(), engine.Profile{}, nil)
			if err == nil || !errors.Is(err, errModelsUnavailable) || len(got) != 0 {
				t.Fatalf("ListModels = %v, %v", got, err)
			}
		})
	}
}

func TestNativeTools(t *testing.T) {
	if !(&Engine{}).NativeTools() {
		t.Fatal("devin must run its own tools")
	}
}

func TestListModelsUsesTheSessionsSelectableSet(t *testing.T) {
	e := &Engine{runSelectable: func(context.Context) ([]string, error) { return []string{"swe-2-1-medium", "swe-2-high"}, nil }}
	got, err := e.ListModels(context.Background(), engine.Profile{}, nil)
	if err != nil || len(got) != 2 || got[1] != "swe-2-high" {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestParseModelOption(t *testing.T) {
	reply := map[string]any{"result": map[string]any{"configOptions": []any{
		map[string]any{"id": "mode", "options": []any{map[string]any{"value": "plan"}}},
		map[string]any{"id": "model", "options": []any{
			map[string]any{"value": "adaptive"}, map[string]any{"value": "swe-2-1-medium"}, map[string]any{"value": "adaptive"}}},
	}}}
	got, err := parseModelOption(reply)
	if err != nil || len(got) != 2 || got[0] != "adaptive" || got[1] != "swe-2-1-medium" {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := parseModelOption(map[string]any{"result": map[string]any{}}); err == nil {
		t.Fatal("a session without the option must be an error")
	}
}

// Live check against the installed devin; set OA_LIVE_DEVIN=1 to run it.
func TestProbeACPModelsLive(t *testing.T) {
	if os.Getenv("OA_LIVE_DEVIN") == "" {
		t.Skip("set OA_LIVE_DEVIN=1")
	}
	got, err := probeACPModels(context.Background())
	if err != nil || len(got) < 10 {
		t.Fatalf("got %d models, err %v", len(got), err)
	}
	for _, m := range got {
		if m == "swe-2-1-max" {
			t.Fatal("swe-2-1-max is not selectable in an acp session on this login")
		}
	}
	t.Logf("%d models", len(got))
}
