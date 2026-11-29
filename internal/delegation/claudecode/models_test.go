package claudecode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// modelListServer is a platform stub answering GET /v1/models.
type modelListServer struct {
	server      *httptest.Server
	hits        atomic.Int32
	lastKey     string
	lastAuth    string
	lastVersion string
	lastPath    string
}

func newModelListServer(t *testing.T, handler http.HandlerFunc) *modelListServer {
	t.Helper()
	s := &modelListServer{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.lastKey = r.Header.Get("x-api-key")
		s.lastAuth = r.Header.Get("Authorization")
		s.lastVersion = r.Header.Get("anthropic-version")
		s.lastPath = r.URL.Path
		handler(w, r)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func jsonHandler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func profileWith(vars map[string]string) engine.Profile {
	return engine.Profile{ID: "p", Name: "执行者", Vars: vars}
}

// Spec delegation-settings scenario "模型先对平台的模型清单": the list is asked
// for at the interface address of the profile, with the profile's credential.
func TestListModelsAsksTheProfilePlatform(t *testing.T) {
	s := newModelListServer(t, jsonHandler(200, `{"data":[{"id":"glm-5.4"},{"id":"glm-5.4-air"},{"id":" glm-4.7 "},{"id":""}],"has_more":false}`))
	e := New()
	got, err := e.ListModels(context.Background(), profileWith(map[string]string{
		"ANTHROPIC_API_KEY":  "secret-key",
		"ANTHROPIC_BASE_URL": s.server.URL + "/",
	}), nil)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	want := []string{"glm-5.4", "glm-5.4-air", "glm-4.7"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("ListModels = %v, want %v", got, want)
	}
	if s.lastPath != "/v1/models" {
		t.Errorf("request path = %q, want /v1/models", s.lastPath)
	}
	if s.lastKey != "secret-key" {
		t.Errorf("x-api-key = %q", s.lastKey)
	}
	if s.lastAuth != "" {
		t.Errorf("an API key must not also be sent as a bearer token, got %q", s.lastAuth)
	}
	if s.lastVersion != "2023-06-01" {
		t.Errorf("anthropic-version = %q", s.lastVersion)
	}
}

// The three credential sources are equals: a key goes in x-api-key, a token
// in Authorization.
func TestListModelsUsesTheCredentialKindOfTheProfile(t *testing.T) {
	e := New()
	cases := []struct {
		name     string
		vars     map[string]string
		wantKey  string
		wantAuth string
	}{
		{"auth token", map[string]string{"ANTHROPIC_AUTH_TOKEN": "secret-token"}, "", "Bearer secret-token"},
		{"subscription token", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "secret-oauth"}, "", "Bearer secret-oauth"},
		{"both tokens", map[string]string{"ANTHROPIC_AUTH_TOKEN": "secret-token", "CLAUDE_CODE_OAUTH_TOKEN": "secret-oauth"}, "", "Bearer secret-token"},
	}
	for _, c := range cases {
		s := newModelListServer(t, jsonHandler(200, `{"data":[]}`))
		// The stub is the platform: a test never asks a real one.
		vars := map[string]string{"ANTHROPIC_BASE_URL": s.server.URL}
		for k, v := range c.vars {
			vars[k] = v
		}
		if _, err := e.ListModels(context.Background(), profileWith(vars), nil); err != nil {
			t.Fatalf("%s: ListModels: %v", c.name, err)
		}
		if s.lastKey != c.wantKey || s.lastAuth != c.wantAuth {
			t.Errorf("%s: key %q auth %q, want key %q auth %q", c.name, s.lastKey, s.lastAuth, c.wantKey, c.wantAuth)
		}
	}
	// A profile without a credential asks nothing.
	s := newModelListServer(t, jsonHandler(200, `{"data":[]}`))
	_, err := e.ListModels(context.Background(), profileWith(map[string]string{"ANTHROPIC_BASE_URL": s.server.URL}), nil)
	if err == nil || !errors.Is(err, errModelsUnavailable) {
		t.Errorf("a profile without a credential must not get a list, got %v", err)
	}
	if s.hits.Load() != 0 {
		t.Errorf("a request left the device without a credential (%d hits)", s.hits.Load())
	}
}

// rewritingTransport answers every request from a stub while recording the
// host and path the client asked for, so a test can check the address a
// default points at without contacting it.
type rewritingTransport struct {
	stub *httptest.Server
	mu   sync.Mutex
	seen []string // "host path" per request
}

func (rt *rewritingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.seen = append(rt.seen, r.URL.Host+" "+r.URL.Path)
	rt.mu.Unlock()
	target, _ := url.Parse(rt.stub.URL)
	clone := r.Clone(r.Context())
	clone.URL.Scheme = target.Scheme
	clone.URL.Host = target.Host
	clone.Host = target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// A profile without an interface address asks the engine's own platform. The
// address is recorded, never contacted.
func TestListModelsDefaultsToTheOfficialPlatform(t *testing.T) {
	stub := newModelListServer(t, jsonHandler(200, `{"data":[{"id":"claude-opus-5-5"}]}`))
	transport := &rewritingTransport{stub: stub.server}
	e := New()
	got, err := e.ListModels(context.Background(), profileWith(map[string]string{"ANTHROPIC_API_KEY": "k"}), transport)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	want := []string{"api.anthropic.com /v1/models"}
	if strings.Join(transport.seen, ";") != strings.Join(want, ";") {
		t.Errorf("asked %v, want %v", transport.seen, want)
	}
	if len(got) != 1 || got[0] != "claude-opus-5-5" {
		t.Errorf("ListModels = %v", got)
	}
}

// A list that cannot be obtained is an error that names a class, never a
// credential, the task or the full address.
func TestListModelsFailures(t *testing.T) {
	e := New()
	cases := []struct {
		name    string
		handler http.HandlerFunc
		reason  string
	}{
		{"not found", jsonHandler(404, `{}`), "status 404"},
		{"unauthorized", jsonHandler(401, `{"error":"bad key"}`), "status 401"},
		{"server error", jsonHandler(500, ``), "status 500"},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://other.example.example/v1/models", http.StatusFound)
		}, "redirect not followed"},
		{"not json", jsonHandler(200, `<html>gateway</html>`), "not a model list"},
		{"not a list", jsonHandler(200, `{"models":["a"]}`), "not a model list"},
		{"data not an array", jsonHandler(200, `{"data":{"id":"a"}}`), "not a model list"},
		{"oversized", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
			chunk := strings.Repeat("x", 64*1024)
			for i := 0; i < 17; i++ {
				_, _ = w.Write([]byte(chunk))
			}
		}, "over"},
	}
	for _, c := range cases {
		s := newModelListServer(t, c.handler)
		got, err := e.ListModels(context.Background(), profileWith(map[string]string{
			"ANTHROPIC_API_KEY": "secret-key", "ANTHROPIC_BASE_URL": s.server.URL + "/private-path",
		}), nil)
		if err == nil {
			t.Errorf("%s: expected an error, got %v", c.name, got)
			continue
		}
		if !errors.Is(err, errModelsUnavailable) {
			t.Errorf("%s: error must wrap errModelsUnavailable, got %v", c.name, err)
		}
		if !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: error = %q, want it to mention %q", c.name, err, c.reason)
		}
		if strings.Contains(err.Error(), "secret-key") || strings.Contains(err.Error(), "private-path") {
			t.Errorf("%s: error leaks the credential or the address: %q", c.name, err)
		}
	}
}

func TestListModelsTimesOut(t *testing.T) {
	release := make(chan struct{})
	s := newModelListServer(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
	})
	e := &Engine{}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := e.ListModels(ctx, profileWith(map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": s.server.URL}), nil)
	close(release)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("err = %v, want a timeout", err)
	}
}

// Spec delegation-settings scenario "模型先对平台的模型清单": whether a
// configured model is offered uses the same comparison as the read-back.
func TestAModelIsOfferedByTheListWithTheReadBackComparison(t *testing.T) {
	e := New()
	compare := func(list []string, configured string) bool {
		for _, id := range list {
			if e.ModelMatches(configured, id) || e.ModelMatches(id, configured) {
				return true
			}
		}
		return false
	}
	cases := []struct {
		name       string
		list       []string
		configured string
		want       bool
	}{
		{"exact", []string{"glm-5.4", "glm-5.4-air"}, "glm-5.4", true},
		{"listed with a suffix", []string{"glm-5.4[1m]"}, "glm-5.4", true},
		{"family name", []string{"claude-opus-5-5", "claude-sonnet-5-5"}, "opus", true},
		{"not offered", []string{"glm-5.4", "glm-5.4-air"}, "glm-4.7", false},
		{"empty list", []string{}, "glm-5.4", false},
	}
	for _, c := range cases {
		if got := compare(c.list, c.configured); got != c.want {
			t.Errorf("%s: offered = %v, want %v", c.name, got, c.want)
		}
	}
}
