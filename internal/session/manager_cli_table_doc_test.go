package session

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The declaration table in docs/CLI_INTEGRATION.md is this package's command
// table rendered. That page once described a hook integration, a per-CLI
// config file and a package name the code never had or no longer has, and
// nothing went red: a hand-written copy of a table drifts. The CLI types are
// read from the source of getCLICommand, so a new type without a doc row
// fails here too, and the failure prints the block to paste.
func TestCLIDeclarationTableMatchesDoc(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "CLI_INTEGRATION.md"))
	if err != nil {
		t.Fatal(err)
	}
	const start, end = "<!-- cli-table-start -->", "<!-- cli-table-end -->"
	text := string(raw)
	from := strings.Index(text, start)
	if from < 0 {
		t.Fatalf("docs/CLI_INTEGRATION.md has no %q marker", start)
	}
	upto := strings.Index(text[from:], end)
	if upto < 0 {
		t.Fatalf("docs/CLI_INTEGRATION.md has no %q marker after %s", end, start)
	}
	have := text[from+len(start) : from+upto]

	want, err := renderCLIDeclarationTable(t)
	if err != nil {
		t.Fatal(err)
	}
	if have != want {
		t.Fatalf("the declaration table in docs/CLI_INTEGRATION.md is out of date.\n--- documented ---%s--- rendered from getCLICommand ---%s(paste the rendered block between %s and %s)",
			have, want, start, end)
	}
}

func renderCLIDeclarationTable(t *testing.T) (string, error) {
	types, err := knownCLITypesFromSource()
	if err != nil {
		return "", err
	}
	m := NewManager()
	var b strings.Builder
	b.WriteString("\n| CLI type | ACP command | PTY command |\n|---|---|---|\n")
	for _, cliType := range types {
		spec, err := m.getCLICommand(cliType)
		if err != nil {
			return "", fmt.Errorf("%s: %w", cliType, err)
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", cliType,
			renderDeclaredCommand(spec.ACP), renderDeclaredCommand(spec.PTY))
	}

	// The two rows that are not table entries: checked against the code, then
	// written in their fixed wording.
	t.Setenv("OA_REPLAY_SHIM", "/nonexistent/replay-shim")
	if spec, err := m.getCLICommand("replay"); err != nil || spec.ACP == nil || spec.PTY != nil {
		return "", fmt.Errorf("replay must be an ACP-only declaration, got %+v (err %v)", spec, err)
	}
	b.WriteString("| `replay` (tests only) | `$OA_REPLAY_SHIM` with `$OA_REPLAY_SHIM_ARGS` | — |\n")
	if spec, err := m.getCLICommand("some-custom-cli"); err != nil || spec.ACP == nil || spec.PTY == nil {
		return "", fmt.Errorf("an unknown type must declare both commands, got %+v (err %v)", spec, err)
	}
	b.WriteString("| anything else | `<name>` | `<name>` |\n")
	return b.String(), nil
}

func renderDeclaredCommand(e *ExecSpec) string {
	if e == nil {
		return "—"
	}
	return "`" + strings.TrimSpace(e.Command+" "+strings.Join(e.Args, " ")) + "`"
}

// knownCLITypesFromSource lists the keys of the `known` table in
// getCLICommand, in source order.
func knownCLITypesFromSource() ([]string, error) {
	raw, err := os.ReadFile("manager.go")
	if err != nil {
		return nil, err
	}
	source := string(raw)
	const head = "known := map[string]CLICommandSpec{"
	from := strings.Index(source, head)
	if from < 0 {
		return nil, fmt.Errorf("manager.go: cannot find %q", head)
	}
	body := source[from+len(head):]
	if upto := strings.Index(body, "\n\t}\n"); upto >= 0 {
		body = body[:upto]
	}
	keys := regexp.MustCompile(`(?m)^\t\t"([a-z0-9-]+)":\s*\{`).FindAllStringSubmatch(body, -1)
	if len(keys) == 0 {
		return nil, fmt.Errorf("manager.go: the known table has no keys of the expected shape")
	}
	types := make([]string, 0, len(keys))
	for _, key := range keys {
		types = append(types, key[1])
	}
	return types, nil
}
