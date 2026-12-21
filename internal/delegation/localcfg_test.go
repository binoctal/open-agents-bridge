package delegation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeLocalTestFile(t *testing.T, root, text string) string {
	t.Helper()
	path := LocalConfigPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadLocalFileValidFullAndPartial(t *testing.T) {
	full := `{
		"version": 1,
		"roles": {
			"commander": {"engine": "claude-code", "identity": {"kind": "host-login"}, "model": "opus"},
			"implementer": {"engine": "claude-code", "identity": {"kind": "profile", "name": "GLM"}, "model": "glm-x", "timeoutMinutes": 60},
			"reviewer": {"engine": "claude-code", "identity": {"kind": "project"}, "model": "sonnet", "timeoutMinutes": 20},
			"acceptor": {"engine": "claude-code", "identity": {"kind": "global"}, "model": "haiku", "timeoutMinutes": 20}
		},
		"timeoutMinutes": 30,
		"implementerPermission": "readonly",
		"installCommand": "go test ./...",
		"gateEnabled": false,
		"templates": {"task": "任务 {{message}}", "review": "评审 {{message}}", "acceptance": "验收 {{message}}"}
	}`
	root := t.TempDir()
	writeLocalTestFile(t, root, full)
	file, err := ReadLocalFile(root)
	if err != nil {
		t.Fatalf("ReadLocalFile full: %v", err)
	}
	if file == nil || file.Version != 1 || file.Roles[RoleReviewer].Identity.Kind != IdentityProject || *file.Roles[RoleImplementer].TimeoutMinutes != 60 || *file.TimeoutMinutes != 30 || *file.ImplementerPermission != PresetReadonly || *file.GateEnabled {
		t.Fatalf("parsed full file incorrectly: %+v", file)
	}
	if file.Roles[RoleImplementer].Identity.Name != "GLM" {
		t.Fatalf("profile name = %q", file.Roles[RoleImplementer].Identity.Name)
	}

	root = t.TempDir()
	writeLocalTestFile(t, root, `{"version":1,"roles":{"reviewer":{"model":"opus"}}}`)
	file, err = ReadLocalFile(root)
	if err != nil {
		t.Fatalf("ReadLocalFile partial: %v", err)
	}
	if file == nil || file.Roles[RoleReviewer].Model == nil || *file.Roles[RoleReviewer].Model != "opus" || file.TimeoutMinutes != nil || file.Templates != nil {
		t.Fatalf("parsed partial file incorrectly: %+v", file)
	}

	file, err = ReadLocalFile(t.TempDir())
	if err != nil || file != nil {
		t.Fatalf("missing file = %+v, %v; want nil, nil", file, err)
	}
}

func TestReadLocalFileRejectsStrictly(t *testing.T) {
	secret := "secret-value-that-must-not-echo"
	cases := []struct {
		name      string
		content   string
		wantField string
		wantText  string
		forbidden string
	}{
		{"unknown top-level field", `{"version":1,"foo":"` + secret + `"}`, "", `未知字段 "foo"`, secret},
		{"unknown role field", `{"version":1,"roles":{"reviewer":{"foo":"` + secret + `"}}}`, "roles.reviewer", `未知字段 "foo"`, secret},
		{"missing version", `{"roles":{}}`, "version", "缺失", ""},
		{"wrong version", `{"version":2}`, "version", "必须是 1", ""},
		{"version wrong type", `{"version":"1"}`, "version", "类型必须是整数", ""},
		{"top timeout below range", `{"version":1,"timeoutMinutes":4}`, "timeoutMinutes", "5–120", ""},
		{"role timeout above range", `{"version":1,"roles":{"reviewer":{"timeoutMinutes":181}}}`, "roles.reviewer.timeoutMinutes", "5–180", ""},
		{"commander timeout", `{"version":1,"roles":{"commander":{"timeoutMinutes":30}}}`, "roles.commander.timeoutMinutes", "指挥者", ""},
		{"identity credential field", `{"version":1,"roles":{"reviewer":{"identity":{"kind":"profile","name":"x","apiKey":"` + secret + `"}}}}`, "roles.reviewer.identity", `未知字段 "apiKey"`, secret},
		{"identity profile without name", `{"version":1,"roles":{"reviewer":{"identity":{"kind":"profile"}}}}`, "roles.reviewer.identity.name", "档案名", ""},
		{"non-profile with name", `{"version":1,"roles":{"reviewer":{"identity":{"kind":"project","name":"x"}}}}`, "roles.reviewer.identity.name", "只给 profile", ""},
		{"permission outside enum", `{"version":1,"implementerPermission":"` + secret + `"}`, "implementerPermission", "standard 或 readonly", secret},
		{"bad json", `{"version":1,`, "file", "JSON", ""},
		{"model wrong type", `{"version":1,"roles":{"reviewer":{"model":3}}}`, "roles.reviewer.model", "类型必须是字符串", ""},
		{"gateEnabled null", `{"version":1,"gateEnabled":null}`, "gateEnabled", "类型必须是布尔值", ""},
		{"installCommand null", `{"version":1,"installCommand":null}`, "installCommand", "类型必须是字符串", ""},
		{"implementerPermission null", `{"version":1,"implementerPermission":null}`, "implementerPermission", "类型必须是字符串", ""},
		{"commander engine null", `{"version":1,"roles":{"commander":{"engine":null}}}`, "roles.commander.engine", "类型必须是字符串", ""},
		{"commander model null", `{"version":1,"roles":{"commander":{"model":null}}}`, "roles.commander.model", "类型必须是字符串", ""},
		{"implementer engine null", `{"version":1,"roles":{"implementer":{"engine":null}}}`, "roles.implementer.engine", "类型必须是字符串", ""},
		{"implementer model null", `{"version":1,"roles":{"implementer":{"model":null}}}`, "roles.implementer.model", "类型必须是字符串", ""},
		{"reviewer engine null", `{"version":1,"roles":{"reviewer":{"engine":null}}}`, "roles.reviewer.engine", "类型必须是字符串", ""},
		{"reviewer model null", `{"version":1,"roles":{"reviewer":{"model":null}}}`, "roles.reviewer.model", "类型必须是字符串", ""},
		{"acceptor engine null", `{"version":1,"roles":{"acceptor":{"engine":null}}}`, "roles.acceptor.engine", "类型必须是字符串", ""},
		{"acceptor model null", `{"version":1,"roles":{"acceptor":{"model":null}}}`, "roles.acceptor.model", "类型必须是字符串", ""},
		{"task template null", `{"version":1,"templates":{"task":null}}`, "templates.task", "类型必须是字符串", ""},
		{"review template null", `{"version":1,"templates":{"review":null}}`, "templates.review", "类型必须是字符串", ""},
		{"acceptance template null", `{"version":1,"templates":{"acceptance":null}}`, "templates.acceptance", "类型必须是字符串", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeLocalTestFile(t, root, tc.content)
			file, err := ReadLocalFile(root)
			if err == nil {
				t.Fatalf("invalid file parsed: %+v", file)
			}
			text := err.Error()
			if tc.wantField != "" && !strings.Contains(text, tc.wantField) {
				t.Fatalf("error %q does not name field %q", text, tc.wantField)
			}
			if !strings.Contains(text, tc.wantText) {
				t.Fatalf("error %q does not contain %q", text, tc.wantText)
			}
			if tc.forbidden != "" && strings.Contains(text, tc.forbidden) {
				t.Fatalf("error echoes a value from the file: %q", text)
			}
			var local *LocalConfigError
			if !errors.As(err, &local) {
				t.Fatalf("error is %T, not LocalConfigError", err)
			}
		})
	}
}

func TestReadLocalFileRejectsNonRegularAndOversized(t *testing.T) {
	targetRoot := t.TempDir()
	target := writeLocalTestFile(t, targetRoot, `{"version":1}`)
	linkedRoot := t.TempDir()
	link := LocalConfigPath(linkedRoot)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLocalFile(linkedRoot); err == nil || !strings.Contains(err.Error(), "file") || !strings.Contains(err.Error(), "普通文件") {
		t.Fatalf("symlink error = %v", err)
	}

	root := t.TempDir()
	big := `{"version":1,"installCommand":"` + strings.Repeat("x", MaxLocalConfigBytes) + `"}`
	writeLocalTestFile(t, root, big)
	if _, err := ReadLocalFile(root); err == nil || !strings.Contains(err.Error(), "file") || !strings.Contains(err.Error(), "256 KiB") {
		t.Fatalf("oversize error = %v", err)
	}
}

func localExportFixture() *LocalFile {
	str := func(s string) *string { return &s }
	num := func(n int) *int { return &n }
	boolean := func(b bool) *bool { return &b }
	return &LocalFile{
		Version: 1,
		Roles: map[string]LocalRole{
			RoleCommander: {Engine: str("claude-code"), Identity: &LocalIdentity{Kind: IdentityHostLogin}, Model: str("opus")},
			RoleReviewer:  {Engine: str("claude-code"), Identity: &LocalIdentity{Kind: IdentityProject}, Model: str("sonnet"), TimeoutMinutes: num(20)},
		},
		TimeoutMinutes:        num(30),
		ImplementerPermission: str(PresetStandard),
		InstallCommand:        str("go test ./..."),
		GateEnabled:           boolean(true),
		Templates:             &LocalTemplates{Task: str("任务 {{message}}"), Review: str("评审 {{message}}"), Acceptance: str("验收 {{message}}")},
	}
}

func TestWriteLocalFileRoundTripAndNoOverwrite(t *testing.T) {
	root := t.TempDir()
	want := localExportFixture()
	if err := WriteLocalFile(root, want, false); err != nil {
		t.Fatalf("WriteLocalFile: %v", err)
	}
	path := LocalConfigPath(root)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %o, want 644", info.Mode().Perm())
	}
	got, err := ReadLocalFile(root)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got == nil || *got.Roles[RoleReviewer].Model != "sonnet" || *got.TimeoutMinutes != 30 {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := localExportFixture()
	*replacement.Roles[RoleReviewer].Model = "changed"
	err = WriteLocalFile(root, replacement, false)
	if !errors.Is(err, ErrLocalConfigExists) {
		t.Fatalf("second write error = %v, want ErrLocalConfigExists", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("existing file changed despite refusal")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".delegation-") && strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestWriteLocalFileOverwriteIsAtomicShape(t *testing.T) {
	root := t.TempDir()
	first := localExportFixture()
	if err := WriteLocalFile(root, first, false); err != nil {
		t.Fatal(err)
	}
	second := localExportFixture()
	*second.TimeoutMinutes = 45
	if err := WriteLocalFile(root, second, true); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	got, err := ReadLocalFile(root)
	if err != nil {
		t.Fatal(err)
	}
	if *got.TimeoutMinutes != 45 {
		t.Fatalf("timeout after overwrite = %d", *got.TimeoutMinutes)
	}
	entries, err := os.ReadDir(filepath.Dir(LocalConfigPath(root)))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "delegation.json" {
			t.Fatalf("unexpected file left in config directory: %s", entry.Name())
		}
	}
}
