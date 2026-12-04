package bridge

// Model-list probe coverage (add-delegation-engine-choice-and-machine-probe):
// the handler fetches the profile's plaintext with the machine token, hands
// it to the engine for one ask, and answers with model ids only — the
// credential reaches the platform and nowhere else, and every failure is a
// note, never an error, mirroring the cloud-side probe's contract.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/api"
	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// probeEngine stands in for the real engine of a probe test: it records the
// profile it was handed and answers a fixed list (or a fixed error).
type probeEngine struct {
	offWireEngine
	mu      sync.Mutex
	profile engine.Profile
	models  []string
	err     error
}

func (e *probeEngine) ID() string { return "probe-engine" }

func (e *probeEngine) ListModels(_ context.Context, p engine.Profile, _ http.RoundTripper) ([]string, error) {
	e.mu.Lock()
	e.profile = p
	e.mu.Unlock()
	return e.models, e.err
}

func (e *probeEngine) handed() engine.Profile {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.profile
}

// useProbeEngine makes every delegationEngines() call of the test answer the
// one stand-in engine. Undone after the test.
func useProbeEngine(t *testing.T, eng *probeEngine) {
	t.Helper()
	previous := delegationEngines
	delegationEngines = func() map[string]engine.Engine {
		return map[string]engine.Engine{eng.ID(): eng}
	}
	t.Cleanup(func() { delegationEngines = previous })
}

// probeCloud serves the machine-token profile read for p-one. hits counts
// the requests that carried the token, so a test can prove the cloud was
// never asked.
func probeCloud(t *testing.T, status int, env map[string]string) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer probe-machine-token" || r.URL.Path != "/api/bridge/engine-profile/p-one" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if status != 200 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"profile": map[string]any{"id": "p-one", "name": "one", "env": env},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// probeBridge is a bridge with just enough wired for a probe: a config (the
// same posture checks read), an api client pointed at the fake cloud, and
// (unless withoutEntry) a non-nil entry.
func probeBridge(serverURL string, withoutEntry bool) *Bridge {
	cfg := &config.Config{ServerURL: serverURL, MachineToken: "probe-machine-token"}
	b := &Bridge{config: cfg, apiClient: api.NewClient(cfg)}
	if !withoutEntry {
		b.delegationEntry = &delegation.Entry{}
	}
	return b
}

const probeSecret = "sk-probe-SECRET-value"

func TestProbeProfileModelsAsksThePlatformWithTheFetchedVars(t *testing.T) {
	srv, _ := probeCloud(t, 200, map[string]string{
		"ANTHROPIC_API_KEY": probeSecret,
		"ANTHROPIC_BASE_URL": "https://gw.intranet.test",
	})
	eng := &probeEngine{models: []string{"glm-5.4", "glm-5.3-flash"}}
	useProbeEngine(t, eng)
	b := probeBridge(srv.URL, false)

	models, note := b.probeProfileModels("p-one", eng.ID())

	if note != "" {
		t.Fatalf("note = %q, want empty", note)
	}
	if strings.Join(models, ",") != "glm-5.3-flash,glm-5.4" {
		t.Fatalf("models = %v, want sorted", models)
	}
	// The engine saw exactly the fetched variables — the whole credential path.
	handed := eng.handed()
	if handed.ID != "p-one" || handed.Vars["ANTHROPIC_API_KEY"] != probeSecret {
		t.Fatalf("engine handed %+v", handed)
	}
}

func TestProbeProfileModelsWithoutEntryIsNoList(t *testing.T) {
	srv, hits := probeCloud(t, 200, nil)
	eng := &probeEngine{models: []string{"m"}}
	useProbeEngine(t, eng)
	b := probeBridge(srv.URL, true)

	if models, note := b.probeProfileModels("p-one", eng.ID()); len(models) != 0 || note != "no_entry" {
		t.Fatalf("probe = (%v, %q), want no list with no_entry", models, note)
	}
	if eng.handed().ID != "" {
		t.Fatal("the engine was asked although the delegation side is off")
	}
	if *hits != 0 {
		t.Fatal("the cloud was read although the delegation side is off")
	}
}

func TestProbeProfileModelsUnknownEngineIsNoList(t *testing.T) {
	srv, hits := probeCloud(t, 200, nil)
	useProbeEngine(t, &probeEngine{models: []string{"m"}})
	b := probeBridge(srv.URL, false)

	if models, note := b.probeProfileModels("p-one", "some-other-engine"); len(models) != 0 || note != "unknown_engine" {
		t.Fatalf("probe = (%v, %q), want no list with unknown_engine", models, note)
	}
	if *hits != 0 {
		t.Fatal("the cloud was read for an engine this bridge does not have")
	}
}

func TestProbeProfileModelsCloudRefusalsAreNoList(t *testing.T) {
	for _, status := range []int{404, 403, 500} {
		srv, _ := probeCloud(t, status, nil)
		useProbeEngine(t, &probeEngine{models: []string{"m"}})
		b := probeBridge(srv.URL, false)
		if models, note := b.probeProfileModels("p-one", "probe-engine"); len(models) != 0 || note != "profile_unavailable" {
			t.Fatalf("status %d: probe = (%v, %q), want profile_unavailable", status, models, note)
		}
	}
}

func TestProbeProfileModelsEngineFailuresAreNoList(t *testing.T) {
	for _, tc := range []struct {
		name string
		eng  *probeEngine
	}{
		{"error", &probeEngine{err: errors.New("dial tcp: no route")}},
		{"empty list", &probeEngine{models: []string{}}},
	} {
		srv, _ := probeCloud(t, 200, map[string]string{"ANTHROPIC_API_KEY": probeSecret})
		useProbeEngine(t, tc.eng)
		b := probeBridge(srv.URL, false)
		if models, note := b.probeProfileModels("p-one", "probe-engine"); len(models) != 0 || note != "no_list" {
			t.Fatalf("%s: probe = (%v, %q), want no_list", tc.name, models, note)
		}
	}
}

func TestHandleDelegationProbeModelsAnswersIdsOnly(t *testing.T) {
	srv, _ := probeCloud(t, 200, map[string]string{"ANTHROPIC_API_KEY": probeSecret})
	eng := &probeEngine{models: []string{"glm-5.4"}}
	useProbeEngine(t, eng)
	b := probeBridge(srv.URL, false)

	b.handleDelegationProbeModels(Message{
		Type:      "delegation:probe_models",
		Payload:   map[string]any{"correlationId": "corr-1", "profileId": "p-one", "engine": eng.ID()},
		Timestamp: time.Now().UnixMilli(),
	})

	b.offlineMu.Lock()
	buffered := append([]Message(nil), b.offlineBuf...)
	b.offlineMu.Unlock()
	if len(buffered) != 1 {
		t.Fatalf("buffered %d messages, want 1", len(buffered))
	}
	if buffered[0].Type != "delegation:probe_models_result" {
		t.Fatalf("type = %q", buffered[0].Type)
	}
	blob, err := json.Marshal(buffered[0].Payload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), probeSecret) {
		t.Fatal("the answer leaks the profile credential")
	}
	var reply delegation.RemoteReply
	if err := json.Unmarshal(blob, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.CorrelationID != "corr-1" || !reply.OK {
		t.Fatalf("reply = %+v", reply)
	}
	var data struct {
		Models []string `json:"models"`
		Note   string   `json:"note"`
	}
	if err := json.Unmarshal(reply.Data, &data); err != nil {
		t.Fatal(err)
	}
	if strings.Join(data.Models, ",") != "glm-5.4" || data.Note != "" {
		t.Fatalf("data = %+v", data)
	}
}

func TestHandleDelegationProbeModelsMalformedRefuses(t *testing.T) {
	b := probeBridge("http://127.0.0.1:1", false)

	b.handleDelegationProbeModels(Message{
		Type:      "delegation:probe_models",
		Payload:   map[string]any{"correlationId": "corr-2"},
		Timestamp: time.Now().UnixMilli(),
	})

	b.offlineMu.Lock()
	buffered := append([]Message(nil), b.offlineBuf...)
	b.offlineMu.Unlock()
	if len(buffered) != 1 || buffered[0].Type != "delegation:probe_models_result" {
		t.Fatalf("buffered = %+v", buffered)
	}
	var reply delegation.RemoteReply
	blob, _ := json.Marshal(buffered[0].Payload)
	if err := json.Unmarshal(blob, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.OK || reply.CorrelationID != "corr-2" || reply.Refusal == "" {
		t.Fatalf("reply = %+v, want a wire-level refusal", reply)
	}
}

func TestProbeHostLoginModelsAsksThePlatformWithTheProcessVars(t *testing.T) {
	// The process credential is what a host-login session inherits: the probe
	// must hand the engine exactly those variables.
	t.Setenv("ANTHROPIC_AUTH_TOKEN", probeSecret)
	t.Setenv("ANTHROPIC_BASE_URL", "https://gw.intranet.test")
	srv, hits := probeCloud(t, 200, nil)
	eng := &probeEngine{models: []string{"glm-5.4", "glm-5.3"}}
	useProbeEngine(t, eng)
	b := probeBridge(srv.URL, false)

	models, note := b.probeHostLoginModels(eng.ID())

	if note != "" {
		t.Fatalf("note = %q, want empty", note)
	}
	if strings.Join(models, ",") != "glm-5.3,glm-5.4" {
		t.Fatalf("models = %v, want sorted", models)
	}
	handed := eng.handed()
	if handed.ID != "host-login" || handed.Vars["ANTHROPIC_AUTH_TOKEN"] != probeSecret {
		t.Fatalf("engine handed %+v", handed)
	}
	if handed.Vars["ANTHROPIC_BASE_URL"] != "https://gw.intranet.test" {
		t.Fatalf("engine handed %+v", handed)
	}
	if *hits != 0 {
		t.Fatal("the cloud was read for a host-login probe, which reads no profile")
	}
}

func TestProbeHostLoginModelsFailuresAreNotes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withoutEntry bool
		engineID     string
		eng          *probeEngine
		note         string
	}{
		{"no entry", true, "probe-engine", &probeEngine{models: []string{"m"}}, "no_entry"},
		{"unknown engine", false, "some-other-engine", &probeEngine{models: []string{"m"}}, "unknown_engine"},
		{"engine error", false, "probe-engine", &probeEngine{err: errors.New("dial tcp: no route")}, "no_list"},
		{"empty list", false, "probe-engine", &probeEngine{}, "no_list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_API_KEY", probeSecret)
			srv, hits := probeCloud(t, 200, nil)
			useProbeEngine(t, tc.eng)
			b := probeBridge(srv.URL, tc.withoutEntry)
			models, note := b.probeHostLoginModels(tc.engineID)
			if len(models) != 0 || note != tc.note {
				t.Fatalf("%s: probe = (%v, %q), want no list with %q", tc.name, models, note, tc.note)
			}
			if *hits != 0 {
				t.Fatal("the cloud was read for a host-login probe")
			}
		})
	}
}

func TestHandleDelegationProbeModelsHostLoginSkipsTheProfileFetch(t *testing.T) {
	t.Setenv("ANTHROPIC_AUTH_TOKEN", probeSecret)
	srv, hits := probeCloud(t, 200, nil)
	eng := &probeEngine{models: []string{"glm-5.4"}}
	useProbeEngine(t, eng)
	b := probeBridge(srv.URL, false)

	b.handleDelegationProbeModels(Message{
		Type:      "delegation:probe_models",
		Payload:   map[string]any{"correlationId": "corr-h", "hostLogin": true, "engine": eng.ID()},
		Timestamp: time.Now().UnixMilli(),
	})

	b.offlineMu.Lock()
	buffered := append([]Message(nil), b.offlineBuf...)
	b.offlineMu.Unlock()
	if len(buffered) != 1 || buffered[0].Type != "delegation:probe_models_result" {
		t.Fatalf("buffered = %+v, want one probe_models_result", buffered)
	}
	var reply delegation.RemoteReply
	blob, _ := json.Marshal(buffered[0].Payload)
	if err := json.Unmarshal(blob, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.CorrelationID != "corr-h" || !reply.OK {
		t.Fatalf("reply = %+v", reply)
	}
	var data struct {
		Models []string `json:"models"`
		Note   string   `json:"note"`
	}
	if err := json.Unmarshal(reply.Data, &data); err != nil {
		t.Fatal(err)
	}
	if strings.Join(data.Models, ",") != "glm-5.4" || data.Note != "" {
		t.Fatalf("data = %+v", data)
	}
	if strings.Contains(string(blob), probeSecret) {
		t.Fatal("the answer leaks the process credential")
	}
	if *hits != 0 {
		t.Fatal("the cloud was read for a host-login probe")
	}
	if eng.handed().ID != "host-login" {
		t.Fatalf("engine handed %+v, want the host-login stand-in", eng.handed())
	}
}

func TestDelegationEngineIDsIsSorted(t *testing.T) {
	eng := &probeEngine{}
	useProbeEngine(t, eng)
	if ids := delegationEngineIDs(); strings.Join(ids, ",") != "probe-engine" {
		t.Fatalf("ids = %v, want the swapped engine alone", ids)
	}
}

// aliasEngine is a probe engine with short names of its own.
type aliasEngine struct{ *probeEngine }

func (aliasEngine) ModelAliases() []string { return []string{"opus", "sonnet"} }

func TestProbeHostLoginModelsPutsTheEngineAliasesFirst(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", probeSecret)
	srv, _ := probeCloud(t, 200, nil)
	inner := &probeEngine{models: []string{"claude-sonnet-5-5", "sonnet", "claude-haiku-5-5"}}
	eng := aliasEngine{inner}
	previous := delegationEngines
	delegationEngines = func() map[string]engine.Engine { return map[string]engine.Engine{eng.ID(): eng} }
	t.Cleanup(func() { delegationEngines = previous })
	b := probeBridge(srv.URL, false)

	models, note := b.probeHostLoginModels(eng.ID())
	if note != "" || strings.Join(models, ",") != "opus,claude-haiku-5-5,claude-sonnet-5-5,sonnet" {
		t.Fatalf("probe = (%v, %q), want the aliases the list lacks first, then the sorted list", models, note)
	}
}
