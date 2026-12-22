package delegation

// Server-WS command channel for the repository-local delegation file
// (ADR 0019): the cloud may ask an online bridge to read the file, or to
// replace an existing one. The strict parser and the atomic writer are the
// same ones the local `delegate config` commands use.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// LocalConfigErrorData is the wire form of one file problem. Path is the
// dotted field path inside the file ("file" for file-level trouble), and
// Reason is the reason the strict parser or the profile check already uses —
// never a value copied out of the file.
type LocalConfigErrorData struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// LocalConfigReadResult is the data of a read answer, and of a successful
// write answer (which is read back immediately after the atomic replace).
type LocalConfigReadResult struct {
	Present   bool                  `json:"present"`
	Path      string                `json:"path"`
	Valid     bool                  `json:"valid"`
	Error     *LocalConfigErrorData `json:"error,omitempty"`
	File      *LocalFile            `json:"file,omitempty"`
	Effective *ConfigShowData       `json:"effective,omitempty"`
	Note      string                `json:"note,omitempty"`
}

func localConfigAbsolutePath(repoRoot string) string {
	path := LocalConfigPath(repoRoot)
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

func localConfigErrorData(err error) *LocalConfigErrorData {
	var local *LocalConfigError
	if errors.As(err, &local) {
		field := local.Field
		if field == "" {
			field = "file"
		}
		return &LocalConfigErrorData{Path: field, Reason: local.Reason}
	}
	return &LocalConfigErrorData{Path: "file", Reason: "本地委托配置文件不可用"}
}

// localConfigProfileMissingData translates ErrProfileMissing — whether the
// pull itself refused a named profile or the merge found it absent — into the
// wire problem. The path is the file field that selected the name; when the
// error does not carry the role, the file itself is scanned for that name.
func localConfigProfileMissingData(err error, file *LocalFile) *LocalConfigErrorData {
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Kind != ErrProfileMissing {
		return nil
	}
	role := configErr.Role
	if role == "" && file != nil && configErr.ProfileName != "" {
		for _, candidate := range append([]string{RoleCommander}, DelegatedRoles...) {
			row, ok := file.Roles[candidate]
			if ok && row.Identity != nil && row.Identity.Kind == IdentityProfile && row.Identity.Name == configErr.ProfileName {
				role = candidate
				break
			}
		}
	}
	path := "file"
	if role != "" {
		path = "roles." + role + ".identity"
	}
	reason := configErr.Message
	if reason == "" {
		reason = "选的身份档案已经不存在"
		if configErr.ProfileName != "" {
			reason = "档案『" + configErr.ProfileName + "』云端找不到，请到网页的委托页建立同名档案，或改用 project/global"
		}
	}
	return &LocalConfigErrorData{Path: path, Reason: reason}
}

// ReadLocalConfigForRemote reads the repository's local file for the server
// WS command channel. A missing file and an invalid file are data, not
// transport errors. The cloud card is pulled only after the file has passed
// strict parsing; when that half cannot be obtained the answer still carries
// the valid file, omits the effective view, and marks cloud_unreachable. A
// profile name the cloud no longer carries is the user's configuration
// problem instead: profile_missing, with the file field that named it.
//
// The pull is raced against ctx rather than merely handed ctx: a transport
// that does not observe cancellation still cannot make the command channel
// outlive its read budget. The losing pull remains bounded by its own
// transport timeout and writes nothing.
func ReadLocalConfigForRemote(ctx context.Context, pull pullConfigFunc, project, repoRoot string) LocalConfigReadResult {
	out := LocalConfigReadResult{Path: localConfigAbsolutePath(repoRoot)}
	file, err := ReadLocalFile(repoRoot)
	if err != nil {
		out.Present = true
		out.Error = localConfigErrorData(err)
		return out
	}
	if file == nil {
		return out
	}
	out.Present = true
	out.Valid = true
	out.File = file

	type pullOutcome struct {
		cfg *Config
		err error
	}
	pulled := make(chan pullOutcome, 1)
	go func() {
		cfg, err := pull(WithIdentityOverrides(ctx, LocalConfigIdentityRoles(file)), project, LocalConfigProfileNames(file)...)
		pulled <- pullOutcome{cfg: cfg, err: err}
	}()

	var cfg *Config
	select {
	case outcome := <-pulled:
		if outcome.err != nil || outcome.cfg == nil {
			if problem := localConfigProfileMissingData(outcome.err, file); problem != nil {
				out.Note = "profile_missing"
				out.Error = problem
			} else {
				out.Note = "cloud_unreachable"
			}
			return out
		}
		cfg = outcome.cfg
	case <-ctx.Done():
		out.Note = "cloud_unreachable"
		return out
	}

	effective, err := applyValidatedLocalConfig(cfg, file, out.Path)
	if err != nil {
		if problem := localConfigProfileMissingData(err, file); problem != nil {
			out.Note = "profile_missing"
			out.Error = problem
		} else {
			out.Note = "cloud_unreachable"
		}
		return out
	}
	shown := BuildConfigShow(effective, file)
	out.Effective = &shown
	return out
}

// Write-refusal sentinels of the command channel. The wire maps them to the
// fixed error codes; keeping them typed here avoids stringly-typed control
// flow in the bridge.
var (
	ErrLocalConfigNoFile     = errors.New("本地委托配置文件不存在")
	ErrLocalConfigNotRegular = errors.New("本地委托配置文件必须是普通文件，不能是符号链接或目录")
)

// WriteLocalConfigBlob validates blob with parseLocalFile itself — not a
// second validator — and atomically replaces an existing regular file. A
// missing file, a symlink and a directory are refusals; nothing is created
// here because v1 creation belongs to `delegate config init` alone.
func WriteLocalConfigBlob(repoRoot string, blob []byte) (*LocalFile, *LocalConfigErrorData, error) {
	if len(blob) > MaxLocalConfigBytes {
		return nil, &LocalConfigErrorData{Path: "file", Reason: fmt.Sprintf("本地委托配置文件不能超过 %d KiB", MaxLocalConfigBytes>>10)}, nil
	}
	file, err := parseLocalFile(blob)
	if err != nil {
		return nil, localConfigErrorData(err), nil
	}

	path := localConfigAbsolutePath(repoRoot)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, ErrLocalConfigNoFile
		}
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, ErrLocalConfigNotRegular
	}
	if err := WriteLocalFile(repoRoot, file, true); err != nil {
		return nil, nil, err
	}
	return file, nil, nil
}
