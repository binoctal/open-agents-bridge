package delegation

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// ConfigPath is the device-token route the bridge pulls the config from.
const ConfigPath = "/api/bridge/delegation-config"

// PullTimeout bounds one pull: a delegation command must not hang on the
// cloud. A variable so a test can shorten it.
var PullTimeout = 15 * time.Second

// maxConfigBody bounds what is read from the cloud.
const maxConfigBody = 4 << 20

// StatusGetter is the part of the cloud client the pull needs. *api.Client
// satisfies it; a test injects a fake.
type StatusGetter interface {
	GetWithStatusTimeout(path string, timeout time.Duration) (body []byte, status int, err error)
}

// Kinds of failure of a pull.
const (
	// ErrUnreachable: the cloud could not be reached at all.
	ErrUnreachable = "unreachable"
	// ErrDisabled: the account is not on the feature-flag list.
	ErrDisabled = "disabled"
	// ErrNotConfigured: nothing was saved yet.
	ErrNotConfigured = "not-configured"
	// ErrProfileMissing: a selected profile no longer exists.
	ErrProfileMissing = "profile-missing"
	// ErrUnsupported: this cloud does not know the route.
	ErrUnsupported = "unsupported"
	// ErrCloudError: any other answer.
	ErrCloudError = "cloud-error"
	// ErrInvalid: the answer is not a config this bridge can read.
	ErrInvalid = "invalid"
	// ErrLocalFile: the local configuration file exists but cannot be used.
	ErrLocalFile = "local-file"
)

// ConfigError says why no usable config could be obtained. A pull never
// returns both a config and an error.
type ConfigError struct {
	Kind string
	// Code is the cloud's error code when it sent one.
	Code string
	// Message is the reason, for the user. It never holds a credential.
	Message string
	// Role and ProfileName say which selection is gone (profile-missing).
	Role        string
	ProfileName string
}

func (e *ConfigError) Error() string { return e.Message }

// PullConfig fetches the delegation config once. The result lives in memory
// only; on any failure it is nil and the error says which of the classes it
// was — so a caller can never start a session on a config it did not get.
// A non-empty project asks for that project's card and sibling repositories
// (ADR 0005); the cloud answers with the account card when the project has
// none of its own.
// identityOverridesKey carries, through the context, the roles whose identity a
// local file already decides (ADR 0019): the cloud then skips the check of the
// card's own profile for them, so a deleted profile the file replaces cannot
// block the pull.
type identityOverridesKey struct{}

// WithIdentityOverrides marks roles whose identity the local file overrides.
func WithIdentityOverrides(ctx context.Context, roles []string) context.Context {
	if len(roles) == 0 {
		return ctx
	}
	return context.WithValue(ctx, identityOverridesKey{}, append([]string(nil), roles...))
}

func identityOverrideRoles(ctx context.Context) []string {
	roles, _ := ctx.Value(identityOverridesKey{}).([]string)
	return roles
}

func PullConfig(ctx context.Context, getter StatusGetter, project string, profileNames ...string) (*Config, error) {
	if err := ctx.Err(); err != nil {
		return nil, &ConfigError{Kind: ErrUnreachable, Message: unreachableMessage(err)}
	}
	path := ConfigPath
	var query []string
	if project != "" {
		query = append(query, "project="+url.QueryEscape(project))
	}
	if len(profileNames) > 0 {
		encoded := make([]string, 0, len(profileNames))
		for _, name := range profileNames {
			encoded = append(encoded, url.QueryEscape(name))
		}
		query = append(query, "profileNames="+strings.Join(encoded, ","))
	}
	if roles := identityOverrideRoles(ctx); len(roles) > 0 {
		query = append(query, "identityOverrides="+strings.Join(roles, ","))
	}
	if len(query) > 0 {
		path += "?" + strings.Join(query, "&")
	}
	body, status, err := getter.GetWithStatusTimeout(path, PullTimeout)
	if status == 0 {
		// No answer at all: the request itself failed.
		return nil, &ConfigError{Kind: ErrUnreachable, Message: unreachableMessage(err)}
	}
	cfg, problem := ClassifyAnswer(status, body)
	if problem != nil {
		return nil, problem
	}
	return cfg, nil
}

// ClassifyAnswer turns one answer of the cloud into a config or a ConfigError.
// It is pure: the status and body are all it sees.
func ClassifyAnswer(status int, body []byte) (*Config, *ConfigError) {
	if len(body) > maxConfigBody {
		return nil, &ConfigError{Kind: ErrInvalid, Message: "云端下发的委托配置过大，无法读取"}
	}
	if status == http.StatusOK {
		var cfg Config
		if err := json.Unmarshal(body, &cfg); err != nil {
			return nil, &ConfigError{Kind: ErrInvalid, Message: "云端下发的委托配置读不懂"}
		}
		if cfg.Settings.Roles == nil {
			return nil, &ConfigError{Kind: ErrInvalid, Message: "云端下发的委托配置里没有角色"}
		}
		if cfg.Profiles == nil {
			cfg.Profiles = map[string]Profile{}
		}
		if cfg.NamedProfiles == nil {
			cfg.NamedProfiles = map[string]Profile{}
		}
		if cfg.ConfigSource == "" {
			cfg.ConfigSource = cfg.Source
		}
		return &cfg, nil
	}

	// An error answer the cloud wrote: a JSON body with a code.
	var payload struct {
		Error struct {
			Code        string `json:"code"`
			Message     string `json:"message"`
			Role        string `json:"role"`
			ProfileName string `json:"profileName"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Error.Code == "" {
		// Not a body this cloud writes for this route.
		if status == http.StatusNotFound {
			return nil, &ConfigError{
				Kind:    ErrUnsupported,
				Code:    "UNSUPPORTED",
				Message: "云端暂不支持委托",
			}
		}
		return nil, &ConfigError{
			Kind:    ErrCloudError,
			Message: "云端返回了意料之外的结果（HTTP " + strconv.Itoa(status) + "）",
		}
	}
	code := payload.Error.Code
	switch code {
	case "DELEGATION_DISABLED":
		return nil, &ConfigError{Kind: ErrDisabled, Code: code, Message: "这个账号还没有开通委托功能"}
	case "NOT_CONFIGURED":
		if status == http.StatusServiceUnavailable {
			return nil, &ConfigError{Kind: ErrNotConfigured, Code: code, Message: "云端暂时拿不到委托配置，请稍后再试"}
		}
		return nil, &ConfigError{Kind: ErrNotConfigured, Code: code, Message: "还没有保存委托配置：请到网页的「委托」页选好四个角色并保存"}
	case "PROFILE_MISSING":
		role := RoleName(payload.Error.Role)
		which := role + "选的身份档案"
		if payload.Error.ProfileName != "" {
			which += "「" + payload.Error.ProfileName + "」"
		}
		return nil, &ConfigError{
			Kind: ErrProfileMissing, Code: code, Role: payload.Error.Role, ProfileName: payload.Error.ProfileName,
			Message: which + "已经不存在，请到网页的「委托」页重新选择",
		}
	}
	// Any other code (the user routes' answers, a future code) is not one
	// this bridge can explain.
	return nil, &ConfigError{
		Kind:    ErrCloudError,
		Code:    code,
		Message: "云端返回了意料之外的结果（HTTP " + strconv.Itoa(status) + "）",
	}
}

// unreachableMessage names the class of a transport failure. The error text
// itself is not shown: it can carry the address and query of the request.
func unreachableMessage(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "云端不可达：连接超时"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "云端不可达：连接超时"
	}
	if err == nil {
		return "云端不可达"
	}
	return "云端不可达：连接失败"
}

// engineProfile converts a profile of the config into the adapter's shape.
func engineProfile(p Profile) engine.Profile {
	return engine.Profile{ID: p.ID, Name: p.Name, Vars: p.Env}
}

// Profile returns the profile a role selected. ok is false when the config
// does not carry it for the role.
func (c *Config) Profile(role string) (Profile, bool) {
	row, ok := c.Settings.Role(role)
	if !ok || row.Identity.Kind != IdentityProfile {
		return Profile{}, false
	}
	// A local file selects a profile by name; the cloud answers those in
	// namedProfiles. The name is the key and needs no id comparison here: the
	// cloud has already resolved exactly the name the file asked for.
	if row.Identity.Name != "" {
		p, ok := c.NamedProfiles[row.Identity.Name]
		return p, ok
	}
	// The cloud sends one profile per role. It must be the one the row
	// selected; anything else is as good as gone.
	p, ok := c.Profiles[role]
	if !ok || p.ID != row.Identity.ProfileID {
		return Profile{}, false
	}
	return p, true
}
