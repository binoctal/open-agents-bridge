package delegation

// Tests of the server-WS local-config command channel's file service (ADR
// 0019): read data shape, cloud-unreachable degradation, strict write
// validation, existing-file requirements and atomic overwrite behavior.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func configChannelPull(cfg *Config, err error) pullConfigFunc {
	return func(context.Context, string, ...string) (*Config, error) { return cfg, err }
}

func roleShow(data *ConfigShowData, role string) ConfigRoleShow {
	for _, row := range data.Roles {
		if row.Role == role {
			return row
		}
	}
	return ConfigRoleShow{}
}

func hasString(list []string, want string) bool {
	for _, one := range list {
		if one == want {
			return true
		}
	}
	return false
}

func TestReadLocalConfigForRemoteMissingFile(t *testing.T) {
	root := t.TempDir()
	pulled := false
	res := ReadLocalConfigForRemote(context.Background(), func(context.Context, string, ...string) (*Config, error) {
		pulled = true
		return validConfig(), nil
	}, "acme/app", root)

	if res.Present || res.Valid || res.File != nil || res.Effective != nil || res.Note != "" {
		t.Fatalf("missing file read = %+v, want present:false with no file or effective view", res)
	}
	if res.Path != LocalConfigPath(root) {
		t.Errorf("path %q, want %q", res.Path, LocalConfigPath(root))
	}
	if pulled {
		t.Error("the cloud was pulled though no local file exists")
	}
}

func TestReadLocalConfigForRemoteValidFileAndEffectiveProvenance(t *testing.T) {
	root := t.TempDir()
	writeLocal(t, root, `{"version":1,"roles":{"reviewer":{"model":"file-reviewer-model"}},"templates":{"task":"文件任务 {{message}}"}}`)
	cfg := validConfig()
	cfg.Source = "project"

	res := ReadLocalConfigForRemote(context.Background(), configChannelPull(cfg, nil), "acme/app", root)
	if !res.Present || !res.Valid || res.File == nil || res.Error != nil {
		t.Fatalf("valid read = %+v", res)
	}
	if got := *res.File.Roles[RoleReviewer].Model; got != "file-reviewer-model" {
		t.Fatalf("file reviewer model %q", got)
	}
	if res.Effective == nil {
		t.Fatalf("effective view missing: %+v", res)
	}
	if res.Effective.Source != ConfigSourceLocalFile {
		t.Errorf("effective source %q, want %q", res.Effective.Source, ConfigSourceLocalFile)
	}
	reviewer := roleShow(res.Effective, RoleReviewer)
	if reviewer.Model != "file-reviewer-model" {
		t.Errorf("effective reviewer model %q, want the file's", reviewer.Model)
	}
	if !hasString(reviewer.FromFile, "model") || hasString(reviewer.FromCloud, "model") {
		t.Errorf("reviewer provenance file=%v cloud=%v, want model from file", reviewer.FromFile, reviewer.FromCloud)
	}
	for _, field := range []string{"engine", "identity", "timeoutMinutes"} {
		if !hasString(reviewer.FromCloud, field) {
			t.Errorf("reviewer %s missing from cloud provenance: %+v", field, reviewer)
		}
	}
	commander := roleShow(res.Effective, RoleCommander)
	if len(commander.FromFile) != 0 || len(commander.FromCloud) != 4 {
		t.Errorf("commander provenance file=%v cloud=%v, want all four from cloud", commander.FromFile, commander.FromCloud)
	}
	if !hasString(res.Effective.TopFromFile, "templates.task") {
		t.Errorf("templates.task missing from top-level file provenance: %v", res.Effective.TopFromFile)
	}
	for _, field := range []string{"timeoutMinutes", "implementerPermission", "installCommand", "gateEnabled", "templates.review", "templates.acceptance"} {
		if !hasString(res.Effective.TopFromCloud, field) {
			t.Errorf("%s missing from top-level cloud provenance: %v", field, res.Effective.TopFromCloud)
		}
	}
}

func TestReadLocalConfigForRemoteInvalidFileIsDataNotTransportError(t *testing.T) {
	root := t.TempDir()
	secret := "SECRET-LOCAL-CONFIG-VALUE"
	writeLocal(t, root, `{"version":1,"implementerPermission":"`+secret+`"}`)
	pulled := false

	res := ReadLocalConfigForRemote(context.Background(), func(context.Context, string, ...string) (*Config, error) {
		pulled = true
		return validConfig(), nil
	}, "acme/app", root)
	if !res.Present || res.Valid || res.File != nil || res.Effective != nil {
		t.Fatalf("invalid read = %+v", res)
	}
	if res.Error == nil {
		t.Fatalf("invalid file carries no error: %+v", res)
	}
	if res.Error.Path != "implementerPermission" {
		t.Errorf("error path %q, want implementerPermission", res.Error.Path)
	}
	if !strings.Contains(res.Error.Reason, "standard 或 readonly") {
		t.Errorf("error reason %q is not the strict parser's", res.Error.Reason)
	}
	if strings.Contains(res.Error.Reason, secret) {
		t.Errorf("error reason echoes a file value: %q", res.Error.Reason)
	}
	if pulled {
		t.Error("the cloud was pulled though strict parsing already failed")
	}
}

func TestReadLocalConfigForRemoteCloudFailureKeepsFile(t *testing.T) {
	root := t.TempDir()
	writeLocal(t, root, `{"version":1,"roles":{"reviewer":{"model":"file-model"}}}`)

	res := ReadLocalConfigForRemote(context.Background(), configChannelPull(nil, errors.New("offline")), "acme/app", root)
	if !res.Present || !res.Valid || res.File == nil {
		t.Fatalf("cloud-failure read lost the file: %+v", res)
	}
	if res.Effective != nil {
		t.Errorf("effective view present despite the failed pull: %+v", res.Effective)
	}
	if res.Note != "cloud_unreachable" {
		t.Errorf("note %q, want cloud_unreachable", res.Note)
	}
}

func TestReadLocalConfigForRemoteProfileMissingIsConfigurationData(t *testing.T) {
	missingPull := configChannelPull(nil, &ConfigError{
		Kind: ErrProfileMissing, ProfileName: "失落档案",
		Message: "评审者选的身份档案「失落档案」已经不存在，请到网页的「委托」页重新选择",
	})
	mergedWithoutProfile := configChannelPull(validConfig(), nil)
	for _, tc := range []struct {
		name string
		pull pullConfigFunc
	}{
		{"the pull reports the missing profile", missingPull},
		{"the merged config lacks the named profile", mergedWithoutProfile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeLocal(t, root, `{"version":1,"roles":{"reviewer":{"identity":{"kind":"profile","name":"失落档案"}}}}`)

			res := ReadLocalConfigForRemote(context.Background(), tc.pull, "acme/app", root)
			if !res.Present || !res.Valid || res.File == nil {
				t.Fatalf("profile-missing read lost the valid file: %+v", res)
			}
			if res.Effective != nil {
				t.Fatalf("effective view present despite the missing profile: %+v", res.Effective)
			}
			if res.Note != "profile_missing" {
				t.Fatalf("note %q, want profile_missing", res.Note)
			}
			if res.Error == nil {
				t.Fatalf("profile-missing read carries no error: %+v", res)
			}
			if res.Error.Path != "roles.reviewer.identity" {
				t.Errorf("error path %q, want roles.reviewer.identity", res.Error.Path)
			}
			if !strings.Contains(res.Error.Reason, "失落档案") {
				t.Errorf("error reason %q does not name the missing profile", res.Error.Reason)
			}
		})
	}
}

func TestReadLocalConfigForRemoteNetworkErrorStaysCloudUnreachable(t *testing.T) {
	root := t.TempDir()
	writeLocal(t, root, `{"version":1,"roles":{"reviewer":{"model":"file-model"}}}`)

	res := ReadLocalConfigForRemote(context.Background(), configChannelPull(nil, errors.New("network down")), "acme/app", root)
	if !res.Present || !res.Valid || res.File == nil {
		t.Fatalf("network-failure read lost the file: %+v", res)
	}
	if res.Effective != nil || res.Note != "cloud_unreachable" || res.Error != nil {
		t.Fatalf("network-failure read = %+v, want only the file plus cloud_unreachable", res)
	}
}

func TestReadLocalConfigForRemotePullHonorsReadTimeout(t *testing.T) {
	root := t.TempDir()
	writeLocal(t, root, `{"version":1}`)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	started := time.Now()
	res := ReadLocalConfigForRemote(ctx, func(context.Context, string, ...string) (*Config, error) {
		<-release
		return validConfig(), nil
	}, "acme/app", root)
	elapsed := time.Since(started)
	close(release)

	if res.Note != "cloud_unreachable" {
		t.Fatalf("timed-out pull read = %+v, want file with cloud_unreachable and no effective view", res)
	}
	if res.Effective != nil {
		t.Fatalf("effective view present after timeout: %+v", res.Effective)
	}
	if !res.Present || !res.Valid || res.File == nil {
		t.Fatalf("timed-out pull read lost the file: %+v", res)
	}
	if elapsed >= time.Second {
		t.Fatalf("read took %v for a blocked pull, want the context budget to bound it", elapsed)
	}
}

const channelWriteInitial = `{"version":1,"roles":{"reviewer":{"model":"initial"}}}`
const channelWriteReplacement = `{"version":1,"roles":{"reviewer":{"model":"replacement"}},"timeoutMinutes":45}`

func TestWriteLocalConfigBlobValidOverwrite(t *testing.T) {
	root := t.TempDir()
	path := writeLocal(t, root, channelWriteInitial)

	file, invalid, err := WriteLocalConfigBlob(root, []byte(channelWriteReplacement))
	if err != nil || invalid != nil {
		t.Fatalf("write = file %+v invalid %+v err %v", file, invalid, err)
	}
	got, err := ReadLocalFile(root)
	if err != nil {
		t.Fatal(err)
	}
	if *got.Roles[RoleReviewer].Model != "replacement" || *got.TimeoutMinutes != 45 {
		t.Fatalf("read back mismatch: %+v", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode %o, want 644", info.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".delegation-") && strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestWriteLocalConfigBlobInvalidLeavesBytesUntouched(t *testing.T) {
	root := t.TempDir()
	path := writeLocal(t, root, channelWriteInitial)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	secret := "SECRET-WRITE-VALUE"
	_, invalid, err := WriteLocalConfigBlob(root, []byte(`{"version":1,"implementerPermission":"`+secret+`"}`))
	if err != nil {
		t.Fatalf("invalid write returned a write error: %v", err)
	}
	if invalid == nil || invalid.Path != "implementerPermission" || !strings.Contains(invalid.Reason, "standard 或 readonly") {
		t.Fatalf("invalid = %+v", invalid)
	}
	if strings.Contains(invalid.Reason, secret) {
		t.Errorf("invalid reason echoes the value: %q", invalid.Reason)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("an invalid write changed the file's bytes")
	}
}

func TestWriteLocalConfigBlobOversizeLeavesBytesUntouched(t *testing.T) {
	root := t.TempDir()
	path := writeLocal(t, root, channelWriteInitial)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	oversize := []byte(`{"version":1,"installCommand":"` + strings.Repeat("x", MaxLocalConfigBytes) + `"}`)
	_, invalid, err := WriteLocalConfigBlob(root, oversize)
	if err != nil || invalid == nil || invalid.Path != "file" || !strings.Contains(invalid.Reason, "256 KiB") {
		t.Fatalf("oversize write = invalid %+v err %v", invalid, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("an oversize write changed the file's bytes")
	}
}

func TestWriteLocalConfigBlobRequiresAnExistingRegularFile(t *testing.T) {
	missingRoot := t.TempDir()
	_, _, err := WriteLocalConfigBlob(missingRoot, []byte(`{"version":1}`))
	if !errors.Is(err, ErrLocalConfigNoFile) {
		t.Fatalf("missing file err %v, want ErrLocalConfigNoFile", err)
	}
	if _, statErr := os.Stat(LocalConfigPath(missingRoot)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a missing file was created: stat err %v", statErr)
	}

	targetRoot := t.TempDir()
	target := writeLocal(t, targetRoot, channelWriteInitial)
	linkedRoot := t.TempDir()
	link := LocalConfigPath(linkedRoot)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, _, err = WriteLocalConfigBlob(linkedRoot, []byte(`{"version":1}`))
	if !errors.Is(err, ErrLocalConfigNotRegular) {
		t.Fatalf("symlink err %v, want ErrLocalConfigNotRegular", err)
	}

	directoryRoot := t.TempDir()
	directory := LocalConfigPath(directoryRoot)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = WriteLocalConfigBlob(directoryRoot, []byte(`{"version":1}`))
	if !errors.Is(err, ErrLocalConfigNotRegular) {
		t.Fatalf("directory err %v, want ErrLocalConfigNotRegular", err)
	}
}
