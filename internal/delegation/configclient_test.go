package delegation

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/api"
	"github.com/binoctal/open-agents-bridge/internal/config"
)

const goodConfigBody = `{"settings":{"roles":{"commander":{"engine":"x","identity":{"kind":"host-login"},"model":"opus"},` +
	`"implementer":{"engine":"x","identity":{"kind":"profile","profileId":"p1"},"model":"glm"}},"timeoutMinutes":30,` +
	`"implementerPermission":"standard","installCommand":"npm install","templates":{"task":"{{message}}","review":"r{{message}}","acceptance":"a{{message}}"}},` +
	`"profiles":{"implementer":{"id":"p1","name":"GLM","env":{"A":"b"}}}}`

func TestClassifyAnswer(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		kind    string
		code    string
		message string
		role    string
		profile string
	}{
		{name: "成功", status: 200, body: goodConfigBody},
		{name: "未开通", status: 403, body: `{"error":{"code":"DELEGATION_DISABLED","message":"flag off"}}`,
			kind: ErrDisabled, code: "DELEGATION_DISABLED", message: "这个账号还没有开通委托功能"},
		{name: "还没保存", status: 404, body: `{"error":{"code":"NOT_CONFIGURED","message":"nothing"}}`,
			kind: ErrNotConfigured, code: "NOT_CONFIGURED", message: "还没有保存委托配置"},
		{name: "云端暂时拿不到", status: 503, body: `{"error":{"code":"NOT_CONFIGURED","message":"kek"}}`,
			kind: ErrNotConfigured, code: "NOT_CONFIGURED", message: "云端暂时拿不到委托配置，请稍后再试"},
		{name: "档案已删", status: 409, body: `{"error":{"code":"PROFILE_MISSING","message":"gone","role":"reviewer","profileName":"旧档案"}}`,
			kind: ErrProfileMissing, code: "PROFILE_MISSING", role: "reviewer", profile: "旧档案", message: "评审者选的身份档案「旧档案」已经不存在"},
		{name: "档案已删但没有名字", status: 409, body: `{"error":{"code":"PROFILE_MISSING","role":"implementer"}}`,
			kind: ErrProfileMissing, code: "PROFILE_MISSING", role: "implementer", message: "执行者选的身份档案已经不存在"},
		{name: "非 JSON 的 404", status: 404, body: "<html>Not Found</html>",
			kind: ErrUnsupported, code: "UNSUPPORTED", message: "云端暂不支持委托"},
		{name: "空 body 的 404", status: 404, body: "", kind: ErrUnsupported, code: "UNSUPPORTED", message: "云端暂不支持委托"},
		{name: "网关的 502", status: 502, body: "bad gateway", kind: ErrCloudError, message: "云端返回了意料之外的结果（HTTP 502）"},
		{name: "不认识的错误码", status: 400, body: `{"error":{"code":"VALIDATION_ERROR","message":"bad"}}`,
			kind: ErrCloudError, code: "VALIDATION_ERROR", message: "云端返回了意料之外的结果（HTTP 400）"},
		{name: "200 但读不懂", status: 200, body: "{not json", kind: ErrInvalid, message: "云端下发的委托配置读不懂"},
		{name: "200 但没有角色", status: 200, body: `{"settings":{"timeoutMinutes":30}}`, kind: ErrInvalid, message: "云端下发的委托配置里没有角色"},
		{name: "200 但是空对象", status: 200, body: `{}`, kind: ErrInvalid, message: "云端下发的委托配置里没有角色"},
		{name: "响应过大", status: 200, body: strings.Repeat(" ", maxConfigBody+1), kind: ErrInvalid, message: "云端下发的委托配置过大，无法读取"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ClassifyAnswer(tc.status, []byte(tc.body))
			if tc.kind == "" {
				if err != nil || cfg == nil {
					t.Fatalf("want a config, got cfg=%v err=%v", cfg, err)
				}
				row, ok := cfg.Settings.Role(RoleImplementer)
				if !ok || row.Model != "glm" || row.Identity.ProfileID != "p1" {
					t.Fatalf("implementer row not read back: %+v", cfg.Settings)
				}
				p, ok := cfg.Profile(RoleImplementer)
				if !ok || p.Name != "GLM" || p.Env["A"] != "b" {
					t.Fatalf("implementer profile not read back: %+v", cfg.Profiles)
				}
				return
			}
			// No failure ever hands back a usable config.
			if cfg != nil {
				t.Fatalf("a failure returned a config: %+v", cfg)
			}
			var ce *ConfigError
			if !errors.As(err, &ce) {
				t.Fatalf("want a *ConfigError, got %T %v", err, err)
			}
			if ce.Kind != tc.kind || ce.Code != tc.code || ce.Role != tc.role || ce.ProfileName != tc.profile {
				t.Fatalf("kind/code/role/profile = %q/%q/%q/%q, want %q/%q/%q/%q", ce.Kind, ce.Code, ce.Role, ce.ProfileName, tc.kind, tc.code, tc.role, tc.profile)
			}
			if !strings.Contains(ce.Message, tc.message) {
				t.Fatalf("message %q does not contain %q", ce.Message, tc.message)
			}
		})
	}
}

// The cloud sends one profile per role. When it is not the one the settings
// row selected, the role has no profile — the reconcile reports it as gone.
func TestProfileMustBeTheSelectedOne(t *testing.T) {
	cfg, err := ClassifyAnswer(200, []byte(goodConfigBody))
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := cfg.Profile(RoleImplementer); !ok || p.ID != "p1" {
		t.Fatalf("got %+v %v", p, ok)
	}
	if _, ok := cfg.Profile(RoleReviewer); ok {
		t.Fatal("a role the answer carries no profile for has none")
	}
	row := cfg.Settings.Roles[RoleCommander]
	if row.Identity.Kind != IdentityHostLogin {
		t.Fatalf("commander row: %+v", row)
	}
	if _, ok := cfg.Profile(RoleCommander); ok {
		t.Fatal("the host login is not a profile")
	}
	mismatch := strings.Replace(goodConfigBody, `"id":"p1"`, `"id":"other"`, 1)
	cfg, err = ClassifyAnswer(200, []byte(mismatch))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Profile(RoleImplementer); ok {
		t.Fatal("a profile another row selected must not be handed out")
	}
	// Profiles are keyed by role; nothing else is a profile.
	cfg, err = ClassifyAnswer(200, []byte(`{"settings":`+`{"roles":{"implementer":{"identity":{"kind":"profile","profileId":"p9"},"model":"m"}}},`+
		`"profiles":{"reviewer":{"id":"p9","env":{"X":"y"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Profile(RoleImplementer); ok {
		t.Fatal("a profile filed under another role must not be handed out")
	}
}

func TestClassifyAnswerNeverEchoesTheCloudMessage(t *testing.T) {
	// The cloud's own message text is not passed on: it can name a value.
	_, err := ClassifyAnswer(409, []byte(`{"error":{"code":"PROFILE_MISSING","message":"env FAKE_KEY=sk-live-123","role":"reviewer"}}`))
	if err == nil || strings.Contains(err.Error(), "sk-live-123") {
		t.Fatalf("the cloud's message leaked into the reason: %v", err)
	}
	// A profile the answer carries on an error is dropped with the config.
	_, err = ClassifyAnswer(400, []byte(`{"error":{"code":"WEIRD"},"settings":`+strings.Replace(goodConfigBody, `"A":"b"`, `"A":"sk-live-123"`, 1)+`}`))
	if err == nil || strings.Contains(err.Error(), "sk-live-123") {
		t.Fatalf("a profile leaked into the reason: %v", err)
	}
}

// fakeGetter answers like the cloud would.
type fakeGetter struct {
	body     []byte
	status   int
	err      error
	paths    []string
	timeouts []time.Duration
}

func (g *fakeGetter) GetWithStatusTimeout(path string, timeout time.Duration) ([]byte, int, error) {
	g.paths = append(g.paths, path)
	g.timeouts = append(g.timeouts, timeout)
	return g.body, g.status, g.err
}

func TestPullConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("成功", func(t *testing.T) {
		g := &fakeGetter{body: []byte(goodConfigBody), status: 200}
		cfg, err := PullConfig(ctx, g, "")
		if err != nil || cfg == nil {
			t.Fatalf("want a config, got %v / %v", cfg, err)
		}
		if len(g.paths) != 1 || g.paths[0] != ConfigPath {
			t.Fatalf("asked %v, want one pull of %s", g.paths, ConfigPath)
		}
		if g.timeouts[0] != PullTimeout {
			t.Fatalf("timeout %v, want %v", g.timeouts[0], PullTimeout)
		}
	})

	t.Run("三种错误码", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			body   string
			kind   string
		}{
			{403, `{"error":{"code":"DELEGATION_DISABLED"}}`, ErrDisabled},
			{404, `{"error":{"code":"NOT_CONFIGURED"}}`, ErrNotConfigured},
			{409, `{"error":{"code":"PROFILE_MISSING","role":"acceptor"}}`, ErrProfileMissing},
		} {
			cfg, err := PullConfig(ctx, &fakeGetter{body: []byte(tc.body), status: tc.status}, "")
			var ce *ConfigError
			if cfg != nil || !errors.As(err, &ce) || ce.Kind != tc.kind {
				t.Fatalf("status %d: cfg=%v err=%v, want kind %s and no config", tc.status, cfg, err, tc.kind)
			}
		}
	})

	t.Run("连接失败", func(t *testing.T) {
		for name, err := range map[string]error{
			"拒绝连接": errors.New("dial tcp 127.0.0.1:1: connection refused"),
			"超时":   &netOpError{timeout: true},
			"取消":   context.Canceled,
		} {
			cfg, got := PullConfig(ctx, &fakeGetter{status: 0, err: err}, "")
			var ce *ConfigError
			if cfg != nil || !errors.As(got, &ce) || ce.Kind != ErrUnreachable {
				t.Fatalf("%s: cfg=%v err=%v, want unreachable and no config", name, cfg, got)
			}
		}
		cfg, got := PullConfig(ctx, &fakeGetter{status: 0, err: nil}, "")
		var ce *ConfigError
		if cfg != nil || !errors.As(got, &ce) || ce.Kind != ErrUnreachable {
			t.Fatalf("no status and no error: cfg=%v err=%v", cfg, got)
		}
	})

	t.Run("已取消的上下文不发请求", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		g := &fakeGetter{body: []byte(goodConfigBody), status: 200}
		cfg, err := PullConfig(cancelled, g, "")
		var ce *ConfigError
		if cfg != nil || !errors.As(err, &ce) || ce.Kind != ErrUnreachable || len(g.paths) != 0 {
			t.Fatalf("cfg=%v err=%v paths=%v", cfg, err, g.paths)
		}
	})
}

type netOpError struct{ timeout bool }

func (e *netOpError) Error() string { return "i/o timeout" }
func (e *netOpError) Timeout() bool { return e.timeout }

// TestPullConfigAgainstAClosedPort runs the real client: a connection nobody
// accepts is "unreachable", never a config.
func TestPullConfigAgainstAClosedPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback listener: %v", err)
	}
	addr := listener.Addr().String()
	listener.Close()
	client := api.NewClient(&config.Config{ServerURL: "ws://" + addr, MachineToken: "machine-token"})
	cfg, err := PullConfig(context.Background(), client, "")
	var ce *ConfigError
	if cfg != nil || !errors.As(err, &ce) || ce.Kind != ErrUnreachable {
		t.Fatalf("cfg=%v err=%v, want unreachable and no config", cfg, err)
	}
	if strings.Contains(err.Error(), "machine-token") {
		t.Fatalf("the reason carries the machine token: %v", err)
	}
}

// TestGetWithStatusTimeoutBodies pins what the real client hands back.
func TestGetWithStatusTimeoutBodies(t *testing.T) {
	var gotAuth, gotPath string
	status := http.StatusOK
	body := goodConfigBody
	server := httptestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	client := api.NewClient(&config.Config{ServerURL: "ws://" + server + "/ws", MachineToken: "machine-token"})

	got, code, err := client.GetWithStatusTimeout(ConfigPath, 2*time.Second)
	if err != nil || code != 200 || string(got) != goodConfigBody {
		t.Fatalf("200: code=%d err=%v body=%q", code, err, got)
	}
	if gotAuth != "Bearer machine-token" || gotPath != ConfigPath {
		t.Fatalf("auth=%q path=%q", gotAuth, gotPath)
	}

	status, body = http.StatusForbidden, `{"error":{"code":"DELEGATION_DISABLED"}}`
	got, code, err = client.GetWithStatusTimeout(ConfigPath, 2*time.Second)
	if code != 403 || !strings.Contains(string(got), "DELEGATION_DISABLED") {
		t.Fatalf("403: code=%d err=%v body=%q — the body must come back with the status", code, err, got)
	}

	// A body over the limit comes back as a failure with no body.
	status, body = 200, strings.Repeat("x", (4<<20)+1)
	got, code, err = client.GetWithStatusTimeout(ConfigPath, 5*time.Second)
	if err == nil || len(got) != 0 || code != 200 {
		t.Fatalf("oversize: code=%d err=%v len=%d", code, err, len(got))
	}
}

// TestPullConfigTimeout runs the real client against a server that never
// answers.
func TestPullConfigTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	client := api.NewClient(&config.Config{ServerURL: "ws://" + server, MachineToken: "t"})
	saved := PullTimeout
	PullTimeout = 300 * time.Millisecond
	defer func() { PullTimeout = saved }()
	started := time.Now()
	cfg, err := PullConfig(context.Background(), client, "")
	close(release)
	var ce *ConfigError
	if cfg != nil || !errors.As(err, &ce) || ce.Kind != ErrUnreachable || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("cfg=%v err=%v", cfg, err)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatalf("the pull did not honour its deadline: %v", time.Since(started))
	}
}

// httptestServer starts a loopback server and stops it when the test ends.
func httptestServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}
