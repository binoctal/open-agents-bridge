package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// npmDefaultTest is the test script `npm init` writes: it tests nothing and
// always fails, so it is no verify command.
const npmDefaultTest = "no test specified"

// DetectVerifyCommand names the command that tests the repository at dir,
// from the files at its top, for a delegation created without a verify
// command (ADR 0005 amendment): go.mod runs go test, Cargo.toml cargo test,
// and a package.json with a real test script runs it with the package
// manager its lock file names. "" when nothing there says how.
func DetectVerifyCommand(dir string) string {
	if isFile(filepath.Join(dir, "go.mod")) {
		return "go test ./..."
	}
	if isFile(filepath.Join(dir, "Cargo.toml")) {
		return "cargo test"
	}
	if script := packageTestScript(filepath.Join(dir, "package.json")); script != "" {
		switch {
		case isFile(filepath.Join(dir, "pnpm-lock.yaml")):
			return "pnpm test"
		case isFile(filepath.Join(dir, "yarn.lock")):
			return "yarn test"
		case isFile(filepath.Join(dir, "bun.lock")), isFile(filepath.Join(dir, "bun.lockb")):
			return "bun run test"
		default:
			return "npm test"
		}
	}
	return ""
}

// packageTestScript is the test script of a package.json, "" when it has
// none, has npm's placeholder, or cannot be read.
func packageTestScript(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var manifest struct {
		Scripts map[string]any `json:"scripts"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return ""
	}
	script, _ := manifest.Scripts["test"].(string)
	script = strings.TrimSpace(script)
	if strings.Contains(script, npmDefaultTest) {
		return ""
	}
	return script
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
