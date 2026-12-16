package delegation

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// ExtractProblemKinds returns the string values of every constant whose name
// starts with "Problem" in the non-test Go sources of sourceDir (this
// package's problems.go) — the round-problem vocabulary pinned as
// DELEGATION_PROBLEM_KINDS in the contracts package and mirrored into
// bridge-message-types.json by scripts/dump-message-types, so a kind renamed
// or added without regenerating fails both suites (v0.13.84, the fourth
// three-end contract). Declaration order is part of the contract: unlike the
// sibling ExtractAgentStatuses (internal/bridge), which sorts, this keeps the
// block's order — problems.go lists waits first, then what went wrong, then
// how the round ended — and both sides' reconciliation tests compare
// sequences, not sets.
func ExtractProblemKinds(sourceDir string) ([]string, error) {
	entries, err := os.ReadDir(sourceDir)
	if err != nil {
		return nil, fmt.Errorf("read dir: %w", err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(sourceDir, name), nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		files = append(files, file)
	}
	seen := map[string]bool{} // two names, one value would already be a bug — surface neither twice
	out := []string{}
	for _, file := range files {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) == 0 || !strings.HasPrefix(vs.Names[0].Name, "Problem") {
					continue
				}
				for _, val := range vs.Values {
					lit, ok := val.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					var s string
					if err := json.Unmarshal([]byte(lit.Value), &s); err == nil && s != "" && !seen[s] {
						seen[s] = true
						out = append(out, s)
					}
				}
			}
		}
	}
	return out, nil
}
