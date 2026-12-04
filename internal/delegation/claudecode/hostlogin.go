package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// The global source of a delegated role also covers this machine's own login
// (ADR 0004): when the global settings name no platform or credential, the
// role runs on the login a plain `claude` uses here.
//
// Only the current access token is handed over, as CLAUDE_CODE_OAUTH_TOKEN in
// the launch environment; the role keeps its private config directory. The
// refresh token never leaves the login: a copy that refreshed would rotate it
// and log the main session out (2026-10-04 incident). Refreshing stays with
// the user's own `claude`, and the token is read afresh every round.
// Measured 2026-12-04 (CLI 2.1.332): an empty config directory plus the
// access token in CLAUDE_CODE_OAUTH_TOKEN answers on the requested model and
// writes no credentials file.

// keychainService is where Claude Code keeps its login on macOS.
const keychainService = "Claude Code-credentials"

// hostLoginRead reads the raw credentials document of this machine's login.
// Tests replace it.
var hostLoginRead = func(dir string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err == nil || runtime.GOOS != "darwin" {
		return data, err
	}
	// The keychain entry belongs to the default config directory; another
	// directory keeps its login elsewhere (not measured), so it has none here.
	home, herr := os.UserHomeDir()
	if herr != nil || filepath.Clean(dir) != filepath.Join(home, ".claude") {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, kerr := exec.CommandContext(ctx, "security", "find-generic-password", "-s", keychainService, "-w").Output()
	if kerr != nil {
		return nil, err
	}
	return out, nil
}

// hostLoginNow is the clock of the expiry check. Tests replace it.
var hostLoginNow = time.Now

// errNoHostLogin: this machine has no login a role could run on.
var errNoHostLogin = errors.New("no host login")

// hostLogin is the access token of this machine's login and when it expires.
func (e *Engine) hostLogin() (token string, expires time.Time, err error) {
	dir := e.globalDir()
	if dir == "" {
		return "", time.Time{}, errNoHostLogin
	}
	data, err := hostLoginRead(dir)
	if err != nil || len(data) == 0 {
		return "", time.Time{}, errNoHostLogin
	}
	var doc struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(data, &doc) != nil || strings.TrimSpace(doc.OAuth.AccessToken) == "" {
		return "", time.Time{}, errNoHostLogin
	}
	if doc.OAuth.ExpiresAt > 0 {
		expires = time.UnixMilli(doc.OAuth.ExpiresAt)
	}
	return strings.TrimSpace(doc.OAuth.AccessToken), expires, nil
}

// HostLoginVars gives the launch variables that put a role of the global
// source on this machine's own login, for need more time at least. nil and ""
// when the global settings name a platform or a credential themselves: the
// login is not wanted then. nil and a reason when it is wanted and cannot be
// used.
func (e *Engine) HostLoginVars(snapshot []byte, need time.Duration) (map[string]string, string) {
	if namesPlatform(snapshot) {
		return nil, ""
	}
	token, expires, err := e.hostLogin()
	if err != nil {
		return nil, "这台电脑也没有登录 Claude Code（在终端运行 claude 并 /login 登录后再试）"
	}
	if !expires.IsZero() {
		left := expires.Sub(hostLoginNow())
		if left < need {
			return nil, fmt.Sprintf("本机登录的访问令牌只剩 %d 分钟，不够这一轮的 %d 分钟；"+
				"Claude Code 会在令牌快到期时自己续期，续期后再试；或把单次超时调短、给这个角色选一个身份档案", max(0, int(left.Minutes())), int(need.Minutes()))
		}
	}
	return map[string]string{envOAuthToken: token}, ""
}
