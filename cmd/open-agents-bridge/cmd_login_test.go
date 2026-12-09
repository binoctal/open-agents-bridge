package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/creack/pty"
	"github.com/spf13/cobra"
)

// `open-agents-bridge login` against a fake control plane (ADR 0014): the
// device-code flow end to end, the polling backoff, the readiness check and
// the start question. The engines are fake executables on a PATH of the
// test's own; no real engine is ever run.

// loginFakeAnswer is one answer of the token endpoint.
type loginFakeAnswer struct {
	status int
	body   string
}

// loginFakeServer is a fake control plane for the login flow: it records what
// the client sent and answers authorize/token/pair from knobs.
type loginFakeServer struct {
	*httptest.Server

	// expiresIn and interval go into the authorize answer.
	expiresIn int
	interval  int

	// tokenScript is consumed one entry per token call; the last entry
	// repeats while it is non-empty. An empty script answers pending.
	tokenScript []loginFakeAnswer

	mu         sync.Mutex
	authReq    map[string]any
	authHeader http.Header
	tokenReqs  []map[string]any
	tokenHdrs  []http.Header
	tokenTimes []time.Time
	pairReq    map[string]any
	pairHeader http.Header
}

func newLoginFakeServer(t *testing.T, expiresIn, interval int, tokens ...loginFakeAnswer) *loginFakeServer {
	t.Helper()
	s := &loginFakeServer{expiresIn: expiresIn, interval: interval, tokenScript: tokens}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/machines/device/authorize", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("authorize body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.authReq, s.authHeader = body, r.Header.Clone()
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":         true,
			"deviceCode":      "dc-test-1234",
			"userCode":        "ABCD-1234",
			"verificationUrl": s.Server.URL + "/device",
			"expiresIn":       s.expiresIn,
			"interval":        s.interval,
		})
	})
	mux.HandleFunc("/api/machines/device/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("token body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.tokenReqs = append(s.tokenReqs, body)
		s.tokenHdrs = append(s.tokenHdrs, r.Header.Clone())
		s.tokenTimes = append(s.tokenTimes, time.Now())
		answer := loginFakeAnswer{status: 200, body: `{"status":"pending"}`}
		if len(s.tokenScript) > 0 {
			answer = s.tokenScript[0]
			if len(s.tokenScript) > 1 {
				s.tokenScript = s.tokenScript[1:]
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	})
	mux.HandleFunc("/api/machines/pair/verify", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("pair body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.pairReq, s.pairHeader = body, r.Header.Clone()
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":      true,
			"userId":       "user-1",
			"machineId":    "m-1",
			"machineName":  "web-name",
			"machineToken": "tok-1",
			"serverUrl":    "",
		})
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Server.Close)
	return s
}

// authorizeWords returns the 4 words the client sent with the request.
func (s *loginFakeServer) authorizeWords() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, _ := s.authReq["words"].([]any)
	out := make([]string, 0, len(raw))
	for _, w := range raw {
		if text, ok := w.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// swapLoginSeams points the login flow's seams at a world of the test: a home
// of its own, a PATH without engines, captured output, no browser, a
// non-terminal standard input, and the given server.
func swapLoginSeams(t *testing.T, serverURL string, out *strings.Builder) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	// A PATH of the test's own: no engine of the machine leaks into the
	// readiness check.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("OPEN_AGENTS_MACHINE", "")
	t.Setenv("SESSION_TOKEN", "")
	prev := [10]any{
		loginServerURL, loginOut, loginStdin, loginStdinIsTerminal, loginOpenBrowser,
		loginMachineName, loginNoBrowser, loginYes, loginUnsafe, loginStagingMode,
	}
	loginServerURL = serverURL
	loginOut = out
	loginStdin = strings.NewReader("\n")
	loginStdinIsTerminal = func() bool { return false }
	loginOpenBrowser = func(string) error { return nil }
	loginMachineName, loginNoBrowser, loginYes, loginUnsafe, loginStagingMode = "", false, false, false, false
	t.Cleanup(func() {
		loginServerURL = prev[0].(string)
		loginOut = prev[1].(io.Writer)
		loginStdin = prev[2].(io.Reader)
		loginStdinIsTerminal = prev[3].(func() bool)
		loginOpenBrowser = prev[4].(func(string) error)
		loginMachineName = prev[5].(string)
		loginNoBrowser = prev[6].(bool)
		loginYes = prev[7].(bool)
		loginUnsafe = prev[8].(bool)
		loginStagingMode = prev[9].(bool)
	})
}

// captureStdout collects what is printed on the real standard output while
// fn runs (used to prove the start was not invoked: start prints there).
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	fn()
	w.Close()
	os.Stdout = old
	return <-done
}

// writeEngine puts a fake engine executable into dir.
func writeEngine(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// The approved flow prints the link, the user code and the 4 fingerprint
// words, pairs through pair/verify with the machine key registered at
// authorize, saves the config like pair, and (no engine, non-terminal stdin)
// prints the start command without asking.
func TestLoginApprovesAndPairs(t *testing.T) {
	s := newLoginFakeServer(t, 600, 3,
		loginFakeAnswer{200, `{"status":"approved","pairCode":"884112"}`})

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)
	var opened []string
	loginOpenBrowser = func(u string) error { opened = append(opened, u); return nil }

	if err := runLogin(loginCmd, nil); err != nil {
		t.Fatalf("login: %v", err)
	}
	text := out.String()

	// The person sees the link, the code and the 4 words on their own line.
	words := s.authorizeWords()
	if len(words) != 4 {
		t.Fatalf("authorize sent %d words, not 4", len(words))
	}
	for _, want := range []string{
		s.Server.URL + "/device",
		"ABCD-1234",
		strings.Join(words, "   "),
		"有效期",
		"在网页上确认看到的是",
		"等待网页确认",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the output does not say %q:\n%s", want, text)
		}
	}
	// The browser was asked to open the link.
	if len(opened) != 1 || opened[0] != s.Server.URL+"/device" {
		t.Errorf("browser opened %v", opened)
	}

	// The pair/verify request carries the code from the approval and the
	// same machine public key and fingerprint as the authorize request.
	s.mu.Lock()
	pairReq, pairHeader := s.pairReq, s.pairHeader
	authReq, authHeader := s.authReq, s.authHeader
	s.mu.Unlock()
	if pairReq == nil {
		t.Fatal("pair/verify was not called")
	}
	if pairReq["pairCode"] != "884112" {
		t.Errorf("pairCode %v, not 884112", pairReq["pairCode"])
	}
	if pairReq["machinePublicKey"] != authReq["machinePublicKey"] || pairReq["machinePublicKey"] == "" {
		t.Errorf("machinePublicKey changed between authorize and pair: %v vs %v",
			authReq["machinePublicKey"], pairReq["machinePublicKey"])
	}
	if pairReq["fingerprint"] != authReq["fingerprint"] || pairReq["fingerprint"] == "" {
		t.Errorf("fingerprint changed between authorize and pair: %v vs %v",
			authReq["fingerprint"], pairReq["fingerprint"])
	}
	for name, header := range map[string]http.Header{"authorize": authHeader, "pair": pairHeader} {
		if got := header.Get("Origin"); got != "http://localhost:5173" {
			t.Errorf("%s sent Origin %q", name, got)
		}
	}

	// The config is saved the way pair saves it.
	names, err := config.ListMachines()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "web-name" {
		t.Fatalf("machines %v, not [web-name]", names)
	}
	cfg, err := config.LoadMachine("web-name")
	if err != nil || cfg.MachineToken != "tok-1" || cfg.MachineID != "m-1" {
		t.Fatalf("saved config: %v %+v", err, cfg)
	}

	// No engine on the PATH: the hint says so, the pairing still stands, and
	// the start question is not asked (non-terminal stdin).
	if !strings.Contains(text, "未检测到") || !strings.Contains(text, "配对已成功") {
		t.Errorf("the no-engine readiness hint is missing:\n%s", text)
	}
	if strings.Contains(text, "现在启动 bridge？") {
		t.Errorf("a non-terminal stdin was asked:\n%s", text)
	}
	if !strings.Contains(text, "open-agents-bridge start -d web-name") {
		t.Errorf("the start command is not printed:\n%s", text)
	}
}

// A denial ends the flow with one Chinese line that says the next step; the
// pair endpoint is never called and no browser is opened with --no-browser.
func TestLoginDenied(t *testing.T) {
	s := newLoginFakeServer(t, 600, 3,
		loginFakeAnswer{200, `{"status":"denied"}`})

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)
	loginNoBrowser = true
	var opened []string
	loginOpenBrowser = func(u string) error { opened = append(opened, u); return nil }

	err := runLogin(loginCmd, nil)
	if !errors.Is(err, errLoginEnded) {
		t.Fatalf("error %v, not errLoginEnded", err)
	}
	text := out.String()
	if !strings.Contains(text, "拒绝") || !strings.Contains(text, "重新运行 open-agents-bridge login") {
		t.Errorf("the denial hint with the next step is missing:\n%s", text)
	}
	if len(opened) != 0 {
		t.Errorf("--no-browser still opened %v", opened)
	}
	s.mu.Lock()
	pairReq := s.pairReq
	s.mu.Unlock()
	if pairReq != nil {
		t.Error("a denial still called pair/verify")
	}
}

// An expired authorization (said by the server) ends with its own hint.
func TestLoginExpiredByServer(t *testing.T) {
	s := newLoginFakeServer(t, 600, 3,
		loginFakeAnswer{200, `{"status":"expired"}`})

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)

	err := runLogin(loginCmd, nil)
	if !errors.Is(err, errLoginEnded) {
		t.Fatalf("error %v, not errLoginEnded", err)
	}
	if !strings.Contains(out.String(), "已过期，重新运行 open-agents-bridge login") {
		t.Errorf("the expiry hint with the next step is missing:\n%s", out.String())
	}
}

// A server that only answers pending ends the flow at the local deadline
// (expiresIn seconds), with the expiry hint.
func TestLoginLocalTimeout(t *testing.T) {
	// interval 1, expiresIn 1: pending at t=0, pending at t=1, deadline
	// passed after that.
	s := newLoginFakeServer(t, 1, 1)

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)

	start := time.Now()
	err := runLogin(loginCmd, nil)
	elapsed := time.Since(start)
	if !errors.Is(err, errLoginEnded) {
		t.Fatalf("error %v, not errLoginEnded", err)
	}
	if !strings.Contains(out.String(), "已过期（等待超时）") {
		t.Errorf("the local-timeout hint is missing:\n%s", out.String())
	}
	if elapsed < time.Second {
		t.Errorf("the flow gave up after %s, before the 1s expiry", elapsed)
	}
	if elapsed > 10*time.Second {
		t.Errorf("the flow waited %s, far past the expiry", elapsed)
	}
}

// A SLOW_DOWN answer grows the polling interval by the fixed 2 seconds: the
// second poll arrives no sooner than interval+2 after the first.
func TestLoginSlowDownBackoff(t *testing.T) {
	if loginSlowDownStep != 2 {
		t.Fatalf("the SLOW_DOWN step is %d, not 2", loginSlowDownStep)
	}
	s := newLoginFakeServer(t, 600, 1,
		loginFakeAnswer{429, `{"error":{"code":"SLOW_DOWN"}}`},
		loginFakeAnswer{200, `{"status":"approved","pairCode":"884112"}`})

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)

	if err := runLogin(loginCmd, nil); err != nil {
		t.Fatalf("login: %v", err)
	}
	s.mu.Lock()
	times := append([]time.Time(nil), s.tokenTimes...)
	s.mu.Unlock()
	if len(times) < 2 {
		t.Fatalf("%d token polls, not at least 2", len(times))
	}
	gap := times[1].Sub(times[0])
	// interval 1 + the 2s SLOW_DOWN step, minus a small scheduling allowance.
	if gap < 2900*time.Millisecond {
		t.Errorf("the poll after SLOW_DOWN came after %s, want at least ~3s", gap)
	}
	if gap > 10*time.Second {
		t.Errorf("the poll after SLOW_DOWN came after %s, far too late", gap)
	}
}

// A Ctrl+C during polling ends cleanly: one hint, the interrupted error, no
// pair call.
func TestLoginPollInterrupted(t *testing.T) {
	s := newLoginFakeServer(t, 600, 5)

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	auth := &deviceAuthorizeResponse{DeviceCode: "dc-test-1234", ExpiresIn: 600, Interval: 5}
	_, err := pollDeviceToken(ctx, s.Server.URL, auth)
	if !errors.Is(err, errLoginInterrupted) {
		t.Fatalf("error %v, not errLoginInterrupted", err)
	}
	if !strings.Contains(out.String(), "已取消登录") {
		t.Errorf("the cancel hint is missing:\n%s", out.String())
	}
	s.mu.Lock()
	pairReq := s.pairReq
	s.mu.Unlock()
	if pairReq != nil {
		t.Error("an interrupted poll still called pair/verify")
	}
}

// On a terminal that answers n, the start question appears exactly once and
// the command is printed instead; nothing reaches the real standard output
// (where `start` prints), so no bridge was started.
func TestLoginAskToStartDeclined(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("reads the standard input through a terminal seam")
	}
	s := newLoginFakeServer(t, 600, 3,
		loginFakeAnswer{200, `{"status":"approved","pairCode":"884112"}`})

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)
	loginStdinIsTerminal = func() bool { return true }
	loginStdin = strings.NewReader("n\n")

	stdoutText := captureStdout(t, func() {
		if err := runLogin(loginCmd, nil); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	text := out.String()
	if got := strings.Count(text, "现在启动 bridge？"); got != 1 {
		t.Errorf("the start question appeared %d times, not once:\n%s", got, text)
	}
	if !strings.Contains(text, "open-agents-bridge start -d web-name") {
		t.Errorf("the start command is not printed:\n%s", text)
	}
	if stdoutText != "" {
		t.Errorf("something was started (printed %q on the real stdout)", stdoutText)
	}
}

// A terminal question that hits EOF instead of an answer is not the default
// yes: nothing starts and the start command is printed.
func TestLoginAskToStartEOFDoesNotStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("reads the standard input through a terminal seam")
	}
	s := newLoginFakeServer(t, 600, 3,
		loginFakeAnswer{200, `{"status":"approved","pairCode":"884112"}`})

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)
	loginStdinIsTerminal = func() bool { return true }
	// An empty reader: the one ReadString returns io.EOF with no line.
	loginStdin = strings.NewReader("")

	if err := runLogin(loginCmd, nil); err != nil {
		t.Fatalf("login: %v", err)
	}
	text := out.String()
	if got := strings.Count(text, "现在启动 bridge？"); got != 1 {
		t.Errorf("the start question appeared %d times, not once:\n%s", got, text)
	}
	if !strings.Contains(text, "open-agents-bridge start -d web-name") {
		t.Errorf("the start command is not printed:\n%s", text)
	}
	if strings.Contains(text, "正在启动 bridge") {
		t.Errorf("an EOF answer still started the bridge:\n%s", text)
	}
}

// An empty line at the question takes the default yes: the start path runs.
// startCmd.Run is swapped for a probe so the test observes the start without
// launching a real bridge against the fake server.
func TestLoginAskToStartEmptyLineStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("reads the standard input through a terminal seam")
	}
	s := newLoginFakeServer(t, 600, 3,
		loginFakeAnswer{200, `{"status":"approved","pairCode":"884112"}`})

	var out strings.Builder
	swapLoginSeams(t, s.Server.URL, &out)
	loginStdinIsTerminal = func() bool { return true }
	loginStdin = strings.NewReader("\n")

	started := 0
	prevRun := startCmd.Run
	prevMachineName, prevStartUnsafe := machineName, startUnsafe
	startCmd.Run = func(cmd *cobra.Command, args []string) { started++ }
	t.Cleanup(func() {
		startCmd.Run = prevRun
		machineName, startUnsafe = prevMachineName, prevStartUnsafe
	})

	if err := runLogin(loginCmd, nil); err != nil {
		t.Fatalf("login: %v", err)
	}
	text := out.String()
	if got := strings.Count(text, "现在启动 bridge？"); got != 1 {
		t.Errorf("the start question appeared %d times, not once:\n%s", got, text)
	}
	if !strings.Contains(text, "正在启动 bridge") {
		t.Errorf("the empty-line default yes did not take the start path:\n%s", text)
	}
	if started != 1 {
		t.Errorf("start ran %d times, not once", started)
	}
}

// A fake engine that replies ends the check with 就绪.
func TestLoginReadyCheckSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("drives a /bin/sh fake engine")
	}
	dir := t.TempDir()
	writeEngine(t, dir, "claude", "echo ok\n")
	t.Setenv("PATH", dir)

	var out strings.Builder
	swapLoginOutForTest(t, &out)
	checkReadiness()
	if !strings.Contains(out.String(), "✓ 就绪") {
		t.Errorf("the ready line is missing:\n%s", out.String())
	}
}

// claude wins over codex even when codex would fail.
func TestLoginReadyCheckPrefersClaude(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("drives /bin/sh fake engines")
	}
	dir := t.TempDir()
	writeEngine(t, dir, "claude", "echo ok\n")
	writeEngine(t, dir, "codex", "echo wrong-engine >&2\nexit 1\n")
	t.Setenv("PATH", dir)

	var out strings.Builder
	swapLoginOutForTest(t, &out)
	checkReadiness()
	if !strings.Contains(out.String(), "claude") || !strings.Contains(out.String(), "✓ 就绪") {
		t.Errorf("claude was not the engine asked:\n%s", out.String())
	}
}

// A failing engine (non-zero exit) is reported with its output tail and a fix
// hint; the pairing is not undone (the check returns nothing).
func TestLoginReadyCheckFailsWithOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("drives a /bin/sh fake engine")
	}
	dir := t.TempDir()
	writeEngine(t, dir, "claude", "echo boom >&2\nexit 3\n")
	t.Setenv("PATH", dir)

	var out strings.Builder
	swapLoginOutForTest(t, &out)
	checkReadiness()
	text := out.String()
	for _, want := range []string{"✗ 未就绪", "boom", "修复提示", "配对本身已成功"} {
		if !strings.Contains(text, want) {
			t.Errorf("the failure report does not say %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "✓ 就绪") {
		t.Errorf("a failed check said ready:\n%s", text)
	}
}

// An engine that never answers within the timeout is reported as a timeout,
// and the check actually gives up on the engine right then: the engine is
// asleep for 2s, so a check that returns well before 1s proves the kill
// landed instead of Run() waiting the sleep out.
func TestLoginReadyCheckTimesOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("drives a /bin/sh fake engine")
	}
	dir := t.TempDir()
	writeEngine(t, dir, "claude", "/bin/sleep 2\necho late\n")
	t.Setenv("PATH", dir)

	prev := loginReadinessTimeout
	loginReadinessTimeout = 150 * time.Millisecond
	t.Cleanup(func() { loginReadinessTimeout = prev })

	var out strings.Builder
	swapLoginOutForTest(t, &out)
	start := time.Now()
	checkReadiness()
	elapsed := time.Since(start)
	text := out.String()
	if !strings.Contains(text, "超时") || !strings.Contains(text, "修复提示") {
		t.Errorf("the timeout report is missing:\n%s", text)
	}
	if strings.Contains(text, "✓ 就绪") {
		t.Errorf("a timed-out check said ready:\n%s", text)
	}
	if elapsed >= time.Second {
		t.Errorf("the check took %s to give up; the engine was not really killed at the deadline", elapsed)
	}
}

// The timeout kills the engine's children too: the fake engine starts a
// grandchild sleep that inherits the output pipes, then hangs itself. Killing
// only the engine would leave Run() waiting on the grandchild's pipes for the
// rest of its 2s sleep; a check that returns well before 1s proves the whole
// group went down.
func TestLoginReadyCheckKillsGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("drives a /bin/sh fake engine")
	}
	dir := t.TempDir()
	writeEngine(t, dir, "claude", "/bin/sleep 2 &\n/bin/sleep 2\necho late\n")
	t.Setenv("PATH", dir)

	prev := loginReadinessTimeout
	loginReadinessTimeout = 150 * time.Millisecond
	t.Cleanup(func() { loginReadinessTimeout = prev })

	var out strings.Builder
	swapLoginOutForTest(t, &out)
	start := time.Now()
	checkReadiness()
	elapsed := time.Since(start)
	text := out.String()
	if !strings.Contains(text, "超时") || !strings.Contains(text, "修复提示") {
		t.Errorf("the timeout report is missing:\n%s", text)
	}
	if elapsed >= time.Second {
		t.Errorf("the check took %s; a grandchild holding the pipes outlived the kill", elapsed)
	}
}

// No engine at all: the hint says to install one, and says the pairing
// stands.
func TestLoginReadyCheckNoEngine(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	var out strings.Builder
	swapLoginOutForTest(t, &out)
	checkReadiness()
	text := out.String()
	if !strings.Contains(text, "未检测到") || !strings.Contains(text, "配对已成功") {
		t.Errorf("the no-engine hint is missing:\n%s", text)
	}
}

// swapLoginOutForTest captures the flow output and puts it back.
func swapLoginOutForTest(t *testing.T, out *strings.Builder) {
	t.Helper()
	prev := loginOut
	loginOut = out
	t.Cleanup(func() { loginOut = prev })
}

// The program's help lists login among its commands (the command table the
// delegate guard tests pin from the other side).
func TestLoginIsListedAmongCommands(t *testing.T) {
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{"--help"})
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})
	if code := run(); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(out.String(), "  login ") {
		t.Errorf("the program's help does not list login:\n%s", out.String())
	}
}

// The real terminal test (loginStdinIsTerminal is NOT swapped): the null
// device is a character device but not a terminal, so a standard input
// redirected from it (`login </dev/null`) must not be asked the start
// question (C4: 非终端不问).
func TestLoginStdinIsTerminalNullDevice(t *testing.T) {
	nullFile, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer nullFile.Close()
	orig := os.Stdin
	os.Stdin = nullFile
	t.Cleanup(func() { os.Stdin = orig })
	if loginStdinIsTerminal() {
		t.Errorf("stdin redirected from %s still counts as a terminal; the start question would be asked of a non-terminal", os.DevNull)
	}
}

// The other side of the same real test: a pseudo terminal is a terminal, so
// the interactive flow keeps asking the start question.
func TestLoginStdinIsTerminalPTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("drives a unix pseudo terminal")
	}
	ptyFile, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo terminal available in this environment: %v", err)
	}
	defer ptyFile.Close()
	defer tty.Close()
	orig := os.Stdin
	os.Stdin = ptyFile
	t.Cleanup(func() { os.Stdin = orig })
	if !loginStdinIsTerminal() {
		t.Error("a real pseudo terminal does not count as a terminal")
	}
}
