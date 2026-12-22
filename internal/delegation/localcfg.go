package delegation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// MaxLocalConfigBytes bounds the local delegation configuration file.
const MaxLocalConfigBytes = 256 << 10

// ErrLocalConfigExists is returned by WriteLocalFile when overwrite is false
// and the file already exists.
var ErrLocalConfigExists = errors.New("本地委托配置文件已经存在")

// LocalConfigError is one problem in the local delegation configuration file.
// Field is the dotted JSON field path when the problem belongs to one; file-
// level problems use "file". Reason never carries a value read from the file:
// a credential pasted into the wrong place is never echoed back.
type LocalConfigError struct {
	File   string
	Field  string
	Reason string
}

func (e *LocalConfigError) Error() string {
	where := e.Field
	if where == "" {
		where = "file"
	}
	if e.File == "" {
		return where + "：" + e.Reason
	}
	return e.File + "：" + where + "：" + e.Reason
}

// LocalFile is the parsed form of <source repository>/.open-agents/delegation.json.
// Every pointer marks whether the field is present: an absent field leaves the
// cloud card's value in effect, a present one overrides exactly that field.
type LocalFile struct {
	Version               int                  `json:"version"`
	Roles                 map[string]LocalRole `json:"roles,omitempty"`
	TimeoutMinutes        *int                 `json:"timeoutMinutes,omitempty"`
	ImplementerPermission *string              `json:"implementerPermission,omitempty"`
	InstallCommand        *string              `json:"installCommand,omitempty"`
	GateEnabled           *bool                `json:"gateEnabled,omitempty"`
	Templates             *LocalTemplates      `json:"templates,omitempty"`
}

// LocalRole is one role's override. TimeoutMinutes is valid only on the three
// delegated roles, never on the commander.
type LocalRole struct {
	Engine         *string        `json:"engine,omitempty"`
	Identity       *LocalIdentity `json:"identity,omitempty"`
	Model          *string        `json:"model,omitempty"`
	TimeoutMinutes *int           `json:"timeoutMinutes,omitempty"`
}

// LocalIdentity is the identity override in the file. A profile is named, never
// written with an id or any credential.
type LocalIdentity struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

// LocalTemplates holds whichever templates the file overrides.
type LocalTemplates struct {
	Task       *string `json:"task,omitempty"`
	Review     *string `json:"review,omitempty"`
	Acceptance *string `json:"acceptance,omitempty"`
}

// LocalConfigPath is where the local delegation configuration of one source
// repository lives.
func LocalConfigPath(repoRoot string) string {
	return filepath.Join(repoRoot, ".open-agents", "delegation.json")
}

// ReadLocalFile reads the local delegation configuration of repoRoot. A file
// that does not exist is no takeover and no error; a file that exists but is
// not a regular file, is too large or does not validate is a LocalConfigError.
func ReadLocalFile(repoRoot string) (*LocalFile, error) {
	path := LocalConfigPath(repoRoot)
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, &LocalConfigError{File: path, Field: "file", Reason: "读不了本地委托配置文件"}
	}
	if !info.Mode().IsRegular() {
		return nil, &LocalConfigError{File: path, Field: "file", Reason: "本地委托配置文件必须是普通文件，不能是符号链接或目录"}
	}
	if info.Size() > MaxLocalConfigBytes {
		return nil, &LocalConfigError{File: path, Field: "file", Reason: fmt.Sprintf("本地委托配置文件不能超过 %d KiB", MaxLocalConfigBytes>>10)}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, &LocalConfigError{File: path, Field: "file", Reason: "读不了本地委托配置文件"}
	}
	file, err := parseLocalFile(data)
	if err != nil {
		var local *LocalConfigError
		if errors.As(err, &local) {
			local.File = path
		}
		return nil, err
	}
	return file, nil
}

// parseLocalFile parses and validates the strict v1 shape.
func parseLocalFile(data []byte) (*LocalFile, error) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, &LocalConfigError{Field: "file", Reason: "不是有效的 JSON"}
	}
	fields, err := localObject(data, "", map[string]bool{
		"version": true, "roles": true, "timeoutMinutes": true, "implementerPermission": true,
		"installCommand": true, "gateEnabled": true, "templates": true,
	})
	if err != nil {
		return nil, err
	}
	versionRaw, ok := fields["version"]
	if !ok {
		return nil, &LocalConfigError{Field: "version", Reason: "version 缺失，必须是 1"}
	}
	version, err := localInt(versionRaw, "version")
	if err != nil {
		return nil, err
	}
	if version != 1 {
		return nil, &LocalConfigError{Field: "version", Reason: "version 必须是 1"}
	}
	out := &LocalFile{Version: version}
	if raw, ok := fields["roles"]; ok {
		roles, err := localObject(raw, "roles", map[string]bool{
			RoleCommander: true, RoleImplementer: true, RoleReviewer: true, RoleAcceptor: true,
		})
		if err != nil {
			return nil, err
		}
		out.Roles = map[string]LocalRole{}
		for role, roleRaw := range roles {
			parsed, err := parseLocalRole(roleRaw, "roles."+role, role)
			if err != nil {
				return nil, err
			}
			out.Roles[role] = parsed
		}
	}
	if raw, ok := fields["timeoutMinutes"]; ok {
		v, err := localBoundedInt(raw, "timeoutMinutes", MinTimeoutMinutes, MaxTimeoutMinutes)
		if err != nil {
			return nil, err
		}
		out.TimeoutMinutes = &v
	}
	if raw, ok := fields["implementerPermission"]; ok {
		v, err := localString(raw, "implementerPermission")
		if err != nil {
			return nil, err
		}
		if v != PresetStandard && v != PresetReadonly {
			return nil, &LocalConfigError{Field: "implementerPermission", Reason: "执行者权限只能是 standard 或 readonly"}
		}
		out.ImplementerPermission = &v
	}
	if raw, ok := fields["installCommand"]; ok {
		v, err := localString(raw, "installCommand")
		if err != nil {
			return nil, err
		}
		if strings.ContainsAny(v, "\r\n") || utf8.RuneCountInString(v) > MaxInstallCommand {
			return nil, &LocalConfigError{Field: "installCommand", Reason: fmt.Sprintf("装依赖命令必须是单行，不超过 %d 字符", MaxInstallCommand)}
		}
		out.InstallCommand = &v
	}
	if raw, ok := fields["gateEnabled"]; ok {
		var v bool
		if !localDecode(raw, &v) {
			return nil, &LocalConfigError{Field: "gateEnabled", Reason: "类型必须是布尔值"}
		}
		out.GateEnabled = &v
	}
	if raw, ok := fields["templates"]; ok {
		templates, err := parseLocalTemplates(raw)
		if err != nil {
			return nil, err
		}
		out.Templates = templates
	}
	return out, nil
}

func parseLocalRole(raw json.RawMessage, path, role string) (LocalRole, error) {
	var out LocalRole
	fields, err := localObject(raw, path, map[string]bool{"engine": true, "identity": true, "model": true, "timeoutMinutes": true})
	if err != nil {
		return out, err
	}
	if raw, ok := fields["engine"]; ok {
		v, err := localString(raw, path+".engine")
		if err != nil {
			return out, err
		}
		if v == "" {
			return out, &LocalConfigError{Field: path + ".engine", Reason: "引擎不能为空"}
		}
		out.Engine = &v
	}
	if raw, ok := fields["identity"]; ok {
		identity, err := parseLocalIdentity(raw, path+".identity")
		if err != nil {
			return out, err
		}
		out.Identity = identity
	}
	if raw, ok := fields["model"]; ok {
		v, err := localString(raw, path+".model")
		if err != nil {
			return out, err
		}
		if utf8.RuneCountInString(v) > MaxModelLength || strings.IndexFunc(v, func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }) >= 0 {
			return out, &LocalConfigError{Field: path + ".model", Reason: fmt.Sprintf("模型名不能超过 %d 字符，也不能含空白字符", MaxModelLength)}
		}
		out.Model = &v
	}
	if raw, ok := fields["timeoutMinutes"]; ok {
		if role == RoleCommander {
			return out, &LocalConfigError{Field: path + ".timeoutMinutes", Reason: "指挥者没有按角色的单轮时限字段"}
		}
		v, err := localBoundedInt(raw, path+".timeoutMinutes", MinTimeoutMinutes, MaxRoleTimeoutMinutes)
		if err != nil {
			return out, err
		}
		out.TimeoutMinutes = &v
	}
	return out, nil
}

func parseLocalIdentity(raw json.RawMessage, path string) (*LocalIdentity, error) {
	fields, err := localObject(raw, path, map[string]bool{"kind": true, "name": true})
	if err != nil {
		return nil, err
	}
	kindRaw, ok := fields["kind"]
	if !ok {
		return nil, &LocalConfigError{Field: path + ".kind", Reason: "identity 缺少 kind"}
	}
	kind, err := localString(kindRaw, path+".kind")
	if err != nil {
		return nil, err
	}
	switch kind {
	case IdentityHostLogin, IdentityProject, IdentityGlobal, IdentityProfile:
	default:
		return nil, &LocalConfigError{Field: path + ".kind", Reason: "身份 kind 只能是 host-login、project、global 或 profile"}
	}
	out := &LocalIdentity{Kind: kind}
	nameRaw, hasName := fields["name"]
	if hasName {
		name, err := localString(nameRaw, path+".name")
		if err != nil {
			return nil, err
		}
		out.Name = name
	}
	if kind == IdentityProfile {
		if !hasName || strings.TrimSpace(out.Name) == "" {
			return nil, &LocalConfigError{Field: path + ".name", Reason: "profile 身份必须写档案名 name"}
		}
	} else if hasName {
		return nil, &LocalConfigError{Field: path + ".name", Reason: "name 只给 profile 身份使用"}
	}
	return out, nil
}

func parseLocalTemplates(raw json.RawMessage) (*LocalTemplates, error) {
	fields, err := localObject(raw, "templates", map[string]bool{"task": true, "review": true, "acceptance": true})
	if err != nil {
		return nil, err
	}
	out := &LocalTemplates{}
	for _, kind := range []string{"task", "review", "acceptance"} {
		raw, ok := fields[kind]
		if !ok {
			continue
		}
		path := "templates." + kind
		v, err := localString(raw, path)
		if err != nil {
			return nil, err
		}
		if problem := templateProblem(v); problem != "" {
			return nil, &LocalConfigError{Field: path, Reason: TemplateName(kind) + problem}
		}
		switch kind {
		case "task":
			out.Task = &v
		case "review":
			out.Review = &v
		default:
			out.Acceptance = &v
		}
	}
	return out, nil
}

// localObject decodes one JSON object and rejects every key outside allowed.
// parent is the dotted path of the object itself; "" is the document root.
func localObject(raw json.RawMessage, parent string, allowed map[string]bool) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if !localDecode(raw, &fields) || fields == nil {
		return nil, &LocalConfigError{Field: parent, Reason: "类型必须是对象"}
	}
	for key := range fields {
		if !allowed[key] {
			return nil, &LocalConfigError{Field: parent, Reason: fmt.Sprintf("未知字段 %q", key)}
		}
	}
	return fields, nil
}

func localString(raw json.RawMessage, path string) (string, error) {
	var v string
	if !localDecode(raw, &v) {
		return "", &LocalConfigError{Field: path, Reason: "类型必须是字符串"}
	}
	return v, nil
}

func localInt(raw json.RawMessage, path string) (int, error) {
	var v int
	if !localDecode(raw, &v) {
		return 0, &LocalConfigError{Field: path, Reason: "类型必须是整数"}
	}
	return v, nil
}

func localBoundedInt(raw json.RawMessage, path string, min, max int) (int, error) {
	v, err := localInt(raw, path)
	if err != nil {
		return 0, err
	}
	if v < min || v > max {
		return 0, &LocalConfigError{Field: path, Reason: fmt.Sprintf("必须是 %d–%d 的整数", min, max)}
	}
	return v, nil
}

func localDecode(raw json.RawMessage, v any) bool {
	// encoding/json decodes null into a non-pointer string, number or bool
	// without an error and leaves the zero value. Null is never a field-level
	// override here: it is the wrong type, exactly as it already is for an
	// object or an integer bound.
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	return dec.Decode(v) == nil && dec.More() == false
}

// WriteLocalFile writes file as the local delegation configuration of repoRoot.
// The write is atomic: content goes to a temporary file in the same directory
// and is then renamed into place. With overwrite false an existing file is
// never replaced; the error matches ErrLocalConfigExists.
func WriteLocalFile(repoRoot string, file *LocalFile, overwrite bool) error {
	if file == nil {
		return errors.New("没有要写出的本地委托配置")
	}
	if file.Version != 1 {
		return errors.New("写出的本地委托配置 version 必须是 1")
	}
	path := LocalConfigPath(repoRoot)
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("建不了本地委托配置目录：%w", err)
	}
	blob, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("本地委托配置写不成 JSON：%w", err)
	}
	blob = append(blob, '\n')
	tmp, err := os.CreateTemp(dir, ".delegation-*.tmp")
	if err != nil {
		return fmt.Errorf("建不了本地委托配置临时文件：%w", err)
	}
	tmpName := tmp.Name()
	complete := false
	defer func() {
		if !complete {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(blob); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写不了本地委托配置临时文件：%w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设不了本地委托配置权限：%w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写不稳本地委托配置临时文件：%w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关不上本地委托配置临时文件：%w", err)
	}
	if overwrite {
		if err := os.Rename(tmpName, path); err != nil {
			return fmt.Errorf("替换不了本地委托配置文件：%w", err)
		}
		complete = true
		return nil
	}
	// A hard link is the atomic no-overwrite install: either the new name
	// appears whole, or the existing file stays exactly as it was.
	if err := os.Link(tmpName, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w：%s", ErrLocalConfigExists, path)
		}
		return fmt.Errorf("安装不了本地委托配置文件：%w", err)
	}
	complete = true
	_ = os.Remove(tmpName)
	return nil
}

// ConfigSourceLocalFile is the effective source when a local file takes over.
const ConfigSourceLocalFile = "local-file"

// LocalConfigProfileNames lists, in stable role order, the profile names a
// local file selects. Duplicates are named once.
func LocalConfigProfileNames(file *LocalFile) []string {
	if file == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		row, ok := file.Roles[role]
		if !ok || row.Identity == nil || row.Identity.Kind != IdentityProfile || row.Identity.Name == "" || seen[row.Identity.Name] {
			continue
		}
		seen[row.Identity.Name] = true
		out = append(out, row.Identity.Name)
	}
	return out
}

// LocalConfigIdentityRoles lists the roles whose identity the file sets, in
// whatever kind: the cloud card's own identity for them is never used.
func LocalConfigIdentityRoles(file *LocalFile) []string {
	if file == nil {
		return nil
	}
	var out []string
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		if row, ok := file.Roles[role]; ok && row.Identity != nil {
			out = append(out, role)
		}
	}
	return out
}

// ApplyLocalConfig overlays file on cloud field by field. Neither input is
// changed; the result's cloud Source stays as it arrived, while ConfigSource
// and LocalFile describe the effective configuration.
func ApplyLocalConfig(cloud *Config, file *LocalFile, path string) *Config {
	out := *cloud
	out.Settings = cloud.Settings
	out.Settings.Roles = make(map[string]RoleConfig, len(cloud.Settings.Roles))
	for role, row := range cloud.Settings.Roles {
		out.Settings.Roles[role] = row
	}
	if file.Roles != nil {
		for role, override := range file.Roles {
			row := out.Settings.Roles[role]
			if override.Engine != nil {
				row.Engine = *override.Engine
			}
			if override.Identity != nil {
				row.Identity = Identity{Kind: override.Identity.Kind, Name: override.Identity.Name}
			}
			if override.Model != nil {
				row.Model = *override.Model
			}
			if override.TimeoutMinutes != nil {
				row.TimeoutMinutes = *override.TimeoutMinutes
			}
			out.Settings.Roles[role] = row
		}
	}
	if file.TimeoutMinutes != nil {
		out.Settings.TimeoutMinutes = *file.TimeoutMinutes
	}
	if file.ImplementerPermission != nil {
		out.Settings.ImplementerPermission = *file.ImplementerPermission
	}
	if file.InstallCommand != nil {
		out.Settings.InstallCommand = *file.InstallCommand
	}
	if file.GateEnabled != nil {
		gate := *file.GateEnabled
		out.Settings.GateEnabled = &gate
	}
	if file.Templates != nil {
		if file.Templates.Task != nil {
			out.Settings.Templates.Task = *file.Templates.Task
		}
		if file.Templates.Review != nil {
			out.Settings.Templates.Review = *file.Templates.Review
		}
		if file.Templates.Acceptance != nil {
			out.Settings.Templates.Acceptance = *file.Templates.Acceptance
		}
	}
	out.ConfigSource = ConfigSourceLocalFile
	out.LocalFile = path
	return &out
}

// cloudConfigSource returns cfg with ConfigSource filled from the cloud card's
// Source when nothing local took over. The input is not mutated.
func cloudConfigSource(cfg *Config) *Config {
	out := *cfg
	if out.ConfigSource == "" {
		out.ConfigSource = out.Source
	}
	return &out
}

type pullConfigFunc func(ctx context.Context, project string, profileNames ...string) (*Config, error)

// sourceRepoRoot is the main checkout of a recorded source repository. A
// linked worktree shares its git directory with that checkout, which is where
// the local delegation configuration file lives; when the trace fails the
// recorded path itself is the best answer left.
func sourceRepoRoot(dir string) string {
	if dir == "" {
		return ""
	}
	if root := repoRootOf(dir); root != "" {
		return root
	}
	return dir
}

// pullEffectiveConfig reads the local file of repoRoot, pulls the cloud card
// (asking for the named profiles the file selects), overlays the file and
// validates the named-profile answers. repoRoot empty means there is no local
// file, exactly as when the file does not exist.
func pullEffectiveConfig(ctx context.Context, pull pullConfigFunc, project, repoRoot string) (*Config, *LocalFile, string, error) {
	var file *LocalFile
	path := ""
	if repoRoot != "" {
		path = LocalConfigPath(repoRoot)
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		var err error
		file, err = ReadLocalFile(repoRoot)
		if err != nil {
			return nil, nil, path, &ConfigError{Kind: ErrLocalFile, Message: err.Error()}
		}
	}
	cfg, err := pull(WithIdentityOverrides(ctx, LocalConfigIdentityRoles(file)), project, LocalConfigProfileNames(file)...)
	if err != nil {
		return nil, nil, path, err
	}
	if cfg == nil {
		return nil, nil, path, &ConfigError{Kind: ErrInvalid, Message: "云端没有给出委托配置"}
	}
	if file == nil {
		return cloudConfigSource(cfg), nil, "", nil
	}
	effective, err := applyValidatedLocalConfig(cfg, file, path)
	if err != nil {
		return nil, nil, path, err
	}
	return effective, file, path, nil
}

// applyValidatedLocalConfig overlays the local file and verifies that every
// profile the file names came back in the cloud answer. It is the merge half
// of pullEffectiveConfig, separated so the server-WS command channel can
// answer with the file even when the cloud half cannot be obtained.
func applyValidatedLocalConfig(cfg *Config, file *LocalFile, path string) (*Config, error) {
	effective := ApplyLocalConfig(cfg, file, path)
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		row, ok := effective.Settings.Role(role)
		if !ok || row.Identity.Kind != IdentityProfile || row.Identity.Name == "" {
			continue
		}
		if _, ok := effective.NamedProfiles[row.Identity.Name]; !ok {
			return nil, &ConfigError{
				Kind: ErrProfileMissing, Role: role, ProfileName: row.Identity.Name,
				Message: "档案『" + row.Identity.Name + "』云端找不到，请到网页的委托页建立同名档案，或改用 project/global",
			}
		}
	}
	return effective, nil
}

// LocalConfigRepoRoot is the root of the repository a directory belongs to,
// with a linked worktree traced back to its source checkout. It exposes the
// command channel's repository locator without duplicating repoRootOf.
func LocalConfigRepoRoot(dir string) string { return repoRootOf(dir) }

// LocalConfigSourceRoot is the source-checkout form of a recorded repository
// path: the same trace as LocalConfigRepoRoot, falling back to the recorded
// path when it is outside a readable git repository.
func LocalConfigSourceRoot(dir string) string { return sourceRepoRoot(dir) }
