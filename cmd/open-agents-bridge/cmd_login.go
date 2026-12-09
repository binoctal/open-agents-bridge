package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/crypto"
	"github.com/binoctal/open-agents-bridge/internal/fingerprint"
	"github.com/binoctal/open-agents-bridge/internal/machinekey"
	"github.com/binoctal/open-agents-bridge/internal/pairwords"
	"github.com/spf13/cobra"
)

// `open-agents-bridge login` pairs this machine with a device authorization
// code (ADR 0014): the terminal prints a verification link, a user code and 4
// fingerprint words; the person approves in an already-logged-in browser after
// checking the words match; the bridge then pairs through the same
// pair/verify call as `pair` and asks whether to start.
//
// The command never installs anything that survives the shell: starting is a
// one-off `start` equivalent in this foreground process, and nothing is ever
// registered to run on its own at boot.

var (
	loginServerURL   string
	loginStagingMode bool
	loginMachineName string
	loginUnsafe      bool
	loginNoBrowser   bool
	loginYes         bool
)

// loginOut is where the flow prints; a seam for tests.
var loginOut io.Writer = os.Stdout

// loginStdin is where the start question is read; a seam for tests.
var loginStdin io.Reader = os.Stdin

// loginStdinIsTerminal says whether the start question may be asked (the
// standard input is an interactive terminal); a seam for tests.
var loginStdinIsTerminal = defaultStdinIsTerminal

// defaultStdinIsTerminal asks the platform's terminal driver (an ioctl on
// unix, GetConsoleMode on Windows), not the file mode: /dev/null (NUL) is a
// character device too, and a redirected standard input must never be asked
// the start question.
func defaultStdinIsTerminal() bool {
	return stdinIsTerminal(os.Stdin)
}

// loginOpenBrowser tries to hand the verification link to the system browser;
// a seam for tests.
var loginOpenBrowser = openURLInBrowser

const (
	// loginSlowDownStep is added to the polling interval on each SLOW_DOWN
	// answer (the interface contract's backoff).
	loginSlowDownStep = 2
	// loginDefaultInterval is used when the server sends no interval.
	loginDefaultInterval = 3
	// loginHTTPTimeout bounds each HTTP request of the flow.
	loginHTTPTimeout = 20 * time.Second
	// loginEngineWaitDelay bounds how long the readiness check keeps waiting
	// for the engine's output pipes after the engine was killed at the
	// deadline: a grandchild holding the pipes must not hold the login flow.
	loginEngineWaitDelay = 2 * time.Second
)

// loginReadinessTimeout bounds the one test message to an engine; a var so
// tests can shrink it.
var loginReadinessTimeout = 60 * time.Second

var (
	// errLoginEnded marks an end state whose Chinese hint with the next step
	// was already printed; the wrapper only picks the exit code.
	errLoginEnded = errors.New("login ended")
	// errLoginInterrupted marks a Ctrl+C during polling.
	errLoginInterrupted = errors.New("login interrupted")
)

var loginCmd = &cobra.Command{
	Use:   "login",
	Short: "Pair this machine with your Open Agents account in one command",
	Long: `Pair this machine with a device authorization code.

1. Run open-agents-bridge login
2. Open the printed link in a browser where you are logged in
3. Check that the 4 fingerprint words match the terminal, then click approve
4. Answer the start question

The old pair command (a 6-digit code from the dashboard) still works and is
not going away.

Examples:
  # Use default production server
  open-agents-bridge login

  # Name the machine and skip the browser
  open-agents-bridge login --name work-pc --no-browser

  # Local development
  open-agents-bridge login --server http://localhost:8787`,
	Run: func(cmd *cobra.Command, args []string) {
		err := runLogin(cmd, args)
		switch {
		case err == nil:
		case errors.Is(err, errLoginInterrupted):
			os.Exit(130)
		case errors.Is(err, errLoginEnded):
			os.Exit(1)
		default:
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	},
}

func init() {
	loginCmd.Flags().StringVarP(&loginServerURL, "server", "s", "", "API server URL (default: production server)")
	loginCmd.Flags().BoolVarP(&loginStagingMode, "staging", "S", false, "Use staging server (api-staging.openagents.top)")
	loginCmd.Flags().StringVarP(&loginMachineName, "name", "n", "", "Machine name (for multi-machine support)")
	loginCmd.Flags().BoolVar(&loginUnsafe, "unsafe-server", false, "Allow a non-official server in an official build (your credentials go to that server)")
	loginCmd.Flags().BoolVar(&loginNoBrowser, "no-browser", false, "Do not try to open the verification link in a browser")
	loginCmd.Flags().BoolVarP(&loginYes, "yes", "y", false, "Start the bridge after pairing without asking")
}

// runLogin runs the whole flow. It returns an error instead of exiting so
// tests can drive it; the cobra wrapper above turns the errors into exit
// codes.
func runLogin(cmd *cobra.Command, args []string) error {
	if loginStagingMode && loginServerURL != "" {
		return errors.New("--staging 和 --server 不能同时使用")
	}
	if loginStagingMode {
		loginServerURL = stagingAPIURL
	}
	if loginServerURL == "" {
		loginServerURL = defaultAPIURL
	}

	// Same server policy as pair: pin the target before anything is sent.
	cp := requireAllowedServer(loginServerURL, loginUnsafe)

	machineName := loginMachineName
	if machineName == "" {
		if host, err := os.Hostname(); err == nil && host != "" {
			machineName = host
		}
	}
	if machineName == "" {
		machineName = "local"
	}

	// The control plane must prove its identity before the machine public
	// key and the hardware fingerprint are sent (same as pair).
	requireServerProof(loginServerURL, loginUnsafe)

	words, err := pairwords.Pick(4)
	if err != nil {
		return fmt.Errorf("生成指纹词: %v", err)
	}

	fmt.Fprintln(loginOut)
	fmt.Fprintln(loginOut, "把这台电脑接入 Open Agents（一条命令配对）")
	fmt.Fprintf(loginOut, "  API 服务器: %s\n", loginServerURL)
	fmt.Fprintf(loginOut, "  配对目标: %s (%s)\n", cp.Host, cp.Label())
	fmt.Fprintln(loginOut)
	fmt.Fprintln(loginOut, "正在生成密钥...")

	keyPair, err := crypto.GenerateKeyPair()
	if err != nil {
		return fmt.Errorf("生成密钥失败: %v", err)
	}
	// The machine key pair is generated up front so the public half is
	// registered in the device authorization and the very same key is bound
	// at pair/verify.
	machinePrivB64, machinePubB64, err := machinekey.Generate()
	if err != nil {
		return fmt.Errorf("生成机器密钥失败: %v", err)
	}

	auth, err := requestDeviceAuthorization(loginServerURL, machineName, fingerprint.Compute(), machinePubB64, words)
	if err != nil {
		return err
	}

	minutes := (auth.ExpiresIn + 59) / 60
	fmt.Fprintf(loginOut, "验证链接: %s\n", auth.VerificationURL)
	fmt.Fprintf(loginOut, "授权码: %s\n", auth.UserCode)
	fmt.Fprintf(loginOut, "有效期: 约 %d 分钟\n", minutes)
	fmt.Fprintln(loginOut)
	fmt.Fprintln(loginOut, "在网页上确认看到的是下面这 4 个词，再点「同意」：")
	fmt.Fprintln(loginOut)
	fmt.Fprintf(loginOut, "        %s\n", strings.Join(words, "   "))
	fmt.Fprintln(loginOut)
	fmt.Fprintln(loginOut, "（如果网页显示的词和上面不同，不要点同意：这次授权不是来自你眼前的终端。）")
	fmt.Fprintln(loginOut)

	if !loginNoBrowser {
		// Best effort: a missing browser or no graphical session is silent,
		// the link is already printed.
		_ = loginOpenBrowser(auth.VerificationURL)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pairCode, err := pollDeviceToken(ctx, loginServerURL, auth)
	// Polling is over: from here on (the start question, the readiness check,
	// the start itself) Ctrl+C is the terminal's default behavior again, not a
	// signal this process swallows. stop is idempotent; the deferred copy only
	// covers the error paths that return above.
	stop()
	if err != nil {
		return err
	}

	// The same pair/verify call as `pair`, with the code the approval
	// produced.
	cfg, err := verifyPairCode(loginServerURL, pairCode, machinePrivB64, machinePubB64, keyPair)
	if err != nil {
		return fmt.Errorf("配对失败: %v", err)
	}

	// The server hands back the URL the bridge will keep connecting to; it
	// is held to the same policy as the one the user typed (same as pair).
	if cfg.ServerURL != "" {
		if _, err := config.CheckServerURL(cfg.ServerURL, loginUnsafe); err != nil {
			return fmt.Errorf("服务端返回了不允许的 URL，已中止: %v", err)
		}
	}
	if cfg.ServerURL == "" {
		wsURL := strings.Replace(loginServerURL, "http://", "ws://", 1)
		wsURL = strings.Replace(wsURL, "https://", "wss://", 1)
		cfg.ServerURL = wsURL
	}

	// Save exactly like pair: --name wins, then the server-provided name.
	saveName := loginMachineName
	if saveName == "" && cfg.MachineName != "" {
		saveName = cfg.MachineName
	}
	if saveName != "" {
		cfg.MachineName = saveName
		if err := config.SaveMachine(saveName, cfg); err != nil {
			return fmt.Errorf("保存配置失败: %v", err)
		}
	} else {
		if err := config.Save(cfg); err != nil {
			return fmt.Errorf("保存配置失败: %v", err)
		}
	}

	displayName := saveName
	if displayName == "" {
		displayName = cfg.MachineID
	}

	fmt.Fprintln(loginOut)
	fmt.Fprintln(loginOut, "✓ 配对成功！")
	fmt.Fprintf(loginOut, "  机器名: %s\n", displayName)
	fmt.Fprintf(loginOut, "  Machine ID: %s\n", cfg.MachineID)
	fmt.Fprintf(loginOut, "  Server: %s\n", cfg.ServerURL)
	fmt.Fprintf(loginOut, "  控制面: %s\n", config.ClassifyControlPlane(cfg.ServerURL).Label())
	fmt.Fprintln(loginOut, "  E2EE: 已启用")
	fmt.Fprintln(loginOut)

	checkReadiness()

	askToStart(cmd, args, displayName)
	return nil
}

// deviceAuthorizeResponse is the answer of POST /api/machines/device/authorize.
type deviceAuthorizeResponse struct {
	Success         bool           `json:"success"`
	DeviceCode      string         `json:"deviceCode"`
	UserCode        string         `json:"userCode"`
	VerificationURL string         `json:"verificationUrl"`
	ExpiresIn       int            `json:"expiresIn"`
	Interval        int            `json:"interval"`
	Error           *ErrorResponse `json:"error,omitempty"`
}

// requestDeviceAuthorization asks the server for one anonymous device
// authorization. The request carries the machine name, the hardware
// fingerprint, the machine public key and the 4 fingerprint words.
func requestDeviceAuthorization(serverURL, machineName, fingerprintValue, machinePubB64 string, words []string) (*deviceAuthorizeResponse, error) {
	apiURL := strings.TrimSuffix(serverURL, "/") + "/api/machines/device/authorize"
	body, _ := json.Marshal(map[string]any{
		"machineName":      machineName,
		"fingerprint":      fingerprintValue,
		"machinePublicKey": machinePubB64,
		"words":            words,
	})
	req, err := http.NewRequest(http.MethodPost, apiURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("创建请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://localhost:5173")
	resp, err := (&http.Client{Timeout: loginHTTPTimeout}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接服务器失败: %v", err)
	}
	defer resp.Body.Close()
	var result deviceAuthorizeResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("解析响应失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		if result.Error != nil {
			return nil, fmt.Errorf("申请授权失败 (HTTP %d): %s: %s", resp.StatusCode, result.Error.Code, result.Error.Message)
		}
		return nil, fmt.Errorf("申请授权失败 (HTTP %d)", resp.StatusCode)
	}
	if !result.Success && result.Error != nil {
		return nil, fmt.Errorf("申请授权失败: %s: %s", result.Error.Code, result.Error.Message)
	}
	if !result.Success {
		return nil, errors.New("申请授权失败")
	}
	if result.DeviceCode == "" || result.UserCode == "" || result.VerificationURL == "" || result.ExpiresIn <= 0 {
		return nil, errors.New("申请授权失败：服务端响应缺少字段")
	}
	if result.Interval <= 0 {
		result.Interval = loginDefaultInterval
	}
	return &result, nil
}

// deviceTokenResponse is the answer of POST /api/machines/device/token.
type deviceTokenResponse struct {
	Status   string `json:"status"`
	PairCode string `json:"pairCode,omitempty"`
	Error    *struct {
		Code string `json:"code"`
	} `json:"error,omitempty"`
}

// pollDeviceToken polls the token endpoint every interval seconds until the
// person approves (which yields the pairCode), denies, the code expires (by
// the server or the local clock), or Ctrl+C. Every end state prints one
// Chinese line with the next step; the returned error only picks the exit
// code.
func pollDeviceToken(ctx context.Context, serverURL string, auth *deviceAuthorizeResponse) (string, error) {
	apiURL := strings.TrimSuffix(serverURL, "/") + "/api/machines/device/token"
	deadline := time.Now().Add(time.Duration(auth.ExpiresIn) * time.Second)
	interval := auth.Interval

	fmt.Fprint(loginOut, "等待网页确认（Ctrl+C 取消）")
	for {
		status, pairCode, slowDown, err := postDeviceToken(ctx, apiURL, auth.DeviceCode)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				// Ctrl+C landed while the request itself was in flight; same
				// end state as a Ctrl+C during the sleep.
				fmt.Fprintln(loginOut)
				fmt.Fprintln(loginOut, "已取消登录。需要时重新运行 open-agents-bridge login。")
				return "", errLoginInterrupted
			}
			// A transport hiccup is not an end state: keep polling until
			// the code expires.
		case slowDown:
			interval += loginSlowDownStep
		case status == "approved":
			fmt.Fprintln(loginOut)
			if pairCode == "" {
				return "", errors.New("服务端同意了授权但没有返回配对码")
			}
			return pairCode, nil
		case status == "denied":
			fmt.Fprintln(loginOut)
			fmt.Fprintln(loginOut, "授权被拒绝：你在网页上点了不同意。重新运行 open-agents-bridge login 可以再次发起。")
			return "", errLoginEnded
		case status == "expired":
			fmt.Fprintln(loginOut)
			fmt.Fprintln(loginOut, "授权码已过期，重新运行 open-agents-bridge login。")
			return "", errLoginEnded
		case status == "pending":
			fmt.Fprint(loginOut, ".")
		default:
			fmt.Fprintln(loginOut)
			return "", fmt.Errorf("服务端返回了未知状态 %q", status)
		}
		if time.Now().After(deadline) {
			fmt.Fprintln(loginOut)
			fmt.Fprintln(loginOut, "授权码已过期（等待超时），重新运行 open-agents-bridge login。")
			return "", errLoginEnded
		}
		if err := sleepLogin(ctx, time.Duration(interval)*time.Second); err != nil {
			fmt.Fprintln(loginOut)
			fmt.Fprintln(loginOut, "已取消登录。需要时重新运行 open-agents-bridge login。")
			return "", errLoginInterrupted
		}
	}
}

// postDeviceToken performs one poll. It returns the status and pairCode of a
// 200 answer, slowDown=true for the 429 SLOW_DOWN answer of the contract, and
// a non-nil err for anything else off-contract (the caller keeps polling
// until the code expires). The request carries ctx, so a Ctrl+C during it
// comes back as ctx.Err() instead of a transport error.
func postDeviceToken(ctx context.Context, apiURL, deviceCode string) (status, pairCode string, slowDown bool, err error) {
	body, _ := json.Marshal(map[string]string{"deviceCode": deviceCode})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(body))
	if err != nil {
		return "", "", false, loginContextError(ctx, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://localhost:5173")
	resp, err := (&http.Client{Timeout: loginHTTPTimeout}).Do(req)
	if err != nil {
		return "", "", false, loginContextError(ctx, err)
	}
	defer resp.Body.Close()
	var result deviceTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", false, fmt.Errorf("解析响应失败: %v", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if result.Error != nil && result.Error.Code == "SLOW_DOWN" {
			return "", "", true, nil
		}
		return "", "", false, fmt.Errorf("HTTP 429 without SLOW_DOWN")
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return result.Status, result.PairCode, false, nil
}

// loginContextError prefers the context's own error when the context is done:
// a request that failed because of a Ctrl+C is the person's cancel, not a
// broken server, and must end the flow as interrupted rather than retry.
func loginContextError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

// sleepLogin waits for d, cut short by Ctrl+C.
func sleepLogin(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = time.Second
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// loginEngines are the engines the readiness check may drive, in priority
// order (claude first). args is the engine's own non-interactive form; the
// prompt is appended as the last argument.
var loginEngines = []struct {
	cliType string
	binary  string
	args    []string
}{
	{"claude", "claude", []string{"-p"}},
	{"codex", "codex", []string{"exec"}},
	{"gemini", "gemini-cli", []string{"-p"}},
	{"opencode", "opencode", []string{"run"}},
}

// loginReadinessPrompt is the one fixed test message. It goes to the engine
// on this machine directly, never through the platform.
const loginReadinessPrompt = "Reply with exactly: ok"

// checkReadiness asks the first installed engine one fixed question and says
// whether this machine is ready. A failure is only reported, never returned:
// the pairing that already succeeded stands (ADR 0014 decision 5).
func checkReadiness() {
	detected := config.DetectInstalledCLIs()
	chosen := -1
	for i := range loginEngines {
		if detected[loginEngines[i].cliType] {
			chosen = i
			break
		}
	}
	fmt.Fprintln(loginOut)
	if chosen < 0 {
		fmt.Fprintln(loginOut, "就绪检查：未检测到 AI 引擎（claude、codex、gemini、opencode）。")
		fmt.Fprintln(loginOut, "  配对已成功。先安装并登录其中一个引擎，再运行 open-agents-bridge start。")
		return
	}
	eng := &loginEngines[chosen]
	fmt.Fprintf(loginOut, "就绪检查：用 %s 发一条测试消息（最长等待 %s）...\n", eng.binary, loginReadinessTimeout)

	ctx, cancel := context.WithTimeout(context.Background(), loginReadinessTimeout)
	defer cancel()
	// No extra environment variables and no config changes: the engine runs
	// exactly as the person would run it.
	cmd := exec.CommandContext(ctx, eng.binary, append(append([]string{}, eng.args...), loginReadinessPrompt)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// Killing the engine alone does not end the check when the engine spawned
	// children that inherited the output pipes: Run() waits on those pipes
	// until every holder exits. Stop waiting on the pipes shortly after the
	// kill, and (on unix) kill the engine's whole process group.
	cmd.WaitDelay = loginEngineWaitDelay
	loginEngineProcessGroup(cmd)
	runErr := cmd.Run()

	if ctx.Err() == context.DeadlineExceeded {
		fmt.Fprintf(loginOut, "✗ 未就绪：测试消息超时（超过 %s 没有回复）。\n", loginReadinessTimeout)
		fmt.Fprintf(loginOut, "  修复提示：手动运行 %s 确认它能正常回复，通常是网络或登录状态的问题。配对本身已成功。\n", eng.binary)
		return
	}
	if runErr != nil {
		var notFound *exec.Error
		if errors.As(runErr, &notFound) {
			fmt.Fprintf(loginOut, "✗ 未就绪：命令不存在（%s）。\n", notFound.Name)
			fmt.Fprintf(loginOut, "  修复提示：确认 %s 已安装并且在 PATH 里。配对本身已成功。\n", eng.binary)
			return
		}
		fmt.Fprintf(loginOut, "✗ 未就绪：%s 退出码非 0（%v），输出尾部：\n", eng.binary, runErr)
		printEngineTail(stdout.String(), stderr.String())
		fmt.Fprintf(loginOut, "  修复提示：手动运行 %s 看它报什么，按提示处理（常见原因是未登录或额度用尽）。配对本身已成功。\n", eng.binary)
		return
	}
	if strings.TrimSpace(stdout.String()) == "" {
		fmt.Fprintf(loginOut, "✗ 未就绪：%s 退出码 0 但没有回复内容，输出尾部：\n", eng.binary)
		printEngineTail(stdout.String(), stderr.String())
		fmt.Fprintf(loginOut, "  修复提示：手动运行 %s 确认它能输出回复。配对本身已成功。\n", eng.binary)
		return
	}
	fmt.Fprintln(loginOut, "✓ 就绪：引擎已回复，这台电脑可以接收任务了。")
}

// printEngineTail shows the last lines of an engine's output when it failed.
func printEngineTail(stdout, stderr string) {
	tail := strings.TrimSpace(stdout + stderr)
	if len(tail) > 400 {
		tail = tail[len(tail)-400:]
	}
	if tail == "" {
		fmt.Fprintln(loginOut, "    （没有输出）")
		return
	}
	for _, line := range strings.Split(tail, "\n") {
		fmt.Fprintf(loginOut, "    %s\n", strings.TrimRight(line, "\r"))
	}
}

// askToStart offers the one-off start (ADR 0014 decision 6): asked once, only
// on a terminal, default yes; --yes skips the question; a non-terminal
// standard input is never asked and only prints the command. Nothing here
// registers anything to run on its own later.
func askToStart(cmd *cobra.Command, args []string, displayName string) {
	start := false
	if loginYes {
		start = true
	} else if loginStdinIsTerminal() {
		fmt.Fprint(loginOut, "现在启动 bridge？[Y/n] ")
		line, readErr := bufio.NewReader(loginStdin).ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		switch {
		case readErr != nil && line == "":
			// EOF without an answer: not the default yes.
			start = false
		case answer == "" || answer == "y" || answer == "yes":
			start = true
		}
	}
	if !start {
		fmt.Fprintf(loginOut, "运行 'open-agents-bridge start -d %s' 启动 bridge。\n", displayName)
		return
	}
	fmt.Fprintln(loginOut, "正在启动 bridge...")
	fmt.Fprintln(loginOut)
	// The same start as `start -d <name>`; no new startup path.
	machineName = displayName
	startUnsafe = loginUnsafe
	startCmd.Run(cmd, args)
}

// openURLInBrowser hands a URL to the system browser. A failure (or no
// graphical session) is silent: the link is already printed.
func openURLInBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
