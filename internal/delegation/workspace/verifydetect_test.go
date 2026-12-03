package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDetectVerifyCommand(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"go module", map[string]string{"go.mod": "module x\n"}, "go test ./..."},
		{"go wins over a package.json beside it", map[string]string{"go.mod": "module x\n", "package.json": `{"scripts":{"test":"vitest"}}`}, "go test ./..."},
		{"cargo", map[string]string{"Cargo.toml": "[package]\n"}, "cargo test"},
		{"npm", map[string]string{"package.json": `{"scripts":{"test":"vitest run"}}`, "package-lock.json": "{}"}, "npm test"},
		{"pnpm", map[string]string{"package.json": `{"scripts":{"test":"vitest run"}}`, "pnpm-lock.yaml": ""}, "pnpm test"},
		{"yarn", map[string]string{"package.json": `{"scripts":{"test":"jest"}}`, "yarn.lock": ""}, "yarn test"},
		{"bun", map[string]string{"package.json": `{"scripts":{"test":"bun test"}}`, "bun.lockb": ""}, "bun run test"},
		{"npm's placeholder is no test", map[string]string{"package.json": `{"scripts":{"test":"echo \"Error: no test specified\" && exit 1"}}`}, ""},
		{"package.json without a test script", map[string]string{"package.json": `{"scripts":{"build":"tsc"}}`}, ""},
		{"broken package.json", map[string]string{"package.json": `{`}, ""},
		{"nothing", map[string]string{"README.md": "hi"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := DetectVerifyCommand(dir); got != tc.want {
				t.Errorf("DetectVerifyCommand = %q, want %q", got, tc.want)
			}
		})
	}
	// A directory named like a marker is not one.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "go.mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := DetectVerifyCommand(dir); got != "" {
		t.Errorf("a go.mod directory gave %q", got)
	}
}
