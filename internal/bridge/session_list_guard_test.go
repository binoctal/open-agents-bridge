package bridge

import (
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// add-local-delegation 5.8 — guard over session enumeration.
//
// sessions.List() returns every session, the delegated (local-only) ones
// included, so a list that reaches the cloud has to come from
// ListWithCloudOutlet(). The product code of this package may therefore not
// read a member called List unless the receiver is on sessionListExemptions
// with a reason: the guard cannot tell types apart, so it refuses everything
// it cannot vouch for. On top of that, the three enumerations the design
// names are checked by function — each has to call ListWithCloudOutlet().

// sessionListExemption is one read of a member named List that is not the
// session manager's.
type sessionListExemption struct {
	file string
	fn   string // bare function name, any receiver; "" for a package-level initializer
	recv string // the receiver as written
	why  string
}

// sessionListExemptions must stay this short.
var sessionListExemptions = []sessionListExemption{
	{file: "contract_export.go", fn: "ExtractDispatchTypes", recv: "sw.Body",
		why: "ast.BlockStmt.List: the statements of an AST switch, not sessions"},
	{file: "contract_export.go", fn: "ExtractDispatchTypes", recv: "cc",
		why: "ast.CaseClause.List: the expressions of an AST case, not sessions"},
	{file: "bridge.go", fn: "sessionReportMetadata", recv: "store",
		why: "delegation.Store.List: delegation records, not sessions"},
	{file: "delegation_localconfig.go", fn: "resolveLocalConfigRoot", recv: "b.delegationStore",
		why: "delegation.Store.List: delegation records scanned to resolve a project label, not sessions"},
}

// cloudOutletEnumerators are the functions the design names as full
// enumerations: each must leave delegated sessions out.
var cloudOutletEnumerators = []string{"sendAllSessionStatus", "handleACPQueryStatus", "handlePermissionResponse"}

// sessionListAccess is one read of a member named List in the product code.
type sessionListAccess struct {
	file string
	fn   string
	recv string
	line int
	text string
}

// exprText renders an expression the way it was written, as far as the
// receivers the guard judges go.
func exprText(expr ast.Expr) string {
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprText(x.X) + "." + x.Sel.Name
	case *ast.StarExpr:
		return "*" + exprText(x.X)
	case *ast.ParenExpr:
		return "(" + exprText(x.X) + ")"
	}
	return "?"
}

// sessionEnumeration finds every read of a member named List in the file and
// counts the ListWithCloudOutlet() calls per function. The count map has an
// entry for every function of the file, 0 included.
func (p productSource) sessionEnumeration() (accesses []sessionListAccess, outletCalls map[string]int) {
	outletCalls = map[string]int{}
	scan := func(fn string, root ast.Node) {
		if _, ok := outletCalls[fn]; !ok {
			outletCalls[fn] = 0
		}
		called := map[*ast.SelectorExpr]bool{}
		ast.Inspect(root, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					called[sel] = true
					if sel.Sel.Name == "ListWithCloudOutlet" {
						outletCalls[fn]++
					}
				}
			}
			return true
		})
		ast.Inspect(root, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "List" {
				return true
			}
			access := sessionListAccess{
				file: p.name,
				fn:   fn,
				recv: exprText(sel.X),
				line: p.fset.Position(sel.Pos()).Line,
				text: p.snippet(sel) + " (not a call)",
			}
			if called[sel] {
				access.text = p.snippet(sel) + "()"
			}
			accesses = append(accesses, access)
			return true
		})
	}
	for _, decl := range p.file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Body != nil {
				scan(functionLabel(decl), decl.Body)
			}
		case *ast.GenDecl:
			if decl.Tok == token.VAR {
				for _, spec := range decl.Specs {
					for _, value := range spec.(*ast.ValueSpec).Values {
						scan("", value)
					}
				}
			}
		}
	}
	return accesses, outletCalls
}

// checkSessionEnumeration compares the product code with the exemptions and
// the list of enumerators. It returns one problem per unexempted read of
// List, per stale exemption, and per enumerator that no longer enumerates
// through ListWithCloudOutlet().
func checkSessionEnumeration(accesses []sessionListAccess, outletCalls map[string]int, exemptions []sessionListExemption) []string {
	var problems []string
	used := make([]bool, len(exemptions))
	for _, access := range accesses {
		hit := -1
		for i, exemption := range exemptions {
			if !used[i] && exemption.file == access.file && exemption.recv == access.recv && sameFunction(access.fn, exemption.fn) {
				hit = i
				break
			}
		}
		if hit < 0 {
			problems = append(problems, fmt.Sprintf(
				"a member named List is read in the product code — sessions.List() is back (add-local-delegation 5.6 / 5.8): %s:%d in %s\n"+
					"\t%s\n"+
					"\tList() returns the delegated (local-only) sessions too. Enumerate with ListWithCloudOutlet(); "+
					"only when the receiver is not the session manager, add it to sessionListExemptions with the reason.",
				access.file, access.line, access.fn, access.text))
			continue
		}
		used[hit] = true
	}
	for i, exemption := range exemptions {
		if !used[i] {
			problems = append(problems, fmt.Sprintf(
				"sessionListExemptions lists %s %s %q (%s), but nothing there reads that member any more — remove the entry",
				exemption.file, exemption.fn, exemption.recv, exemption.why))
		}
	}
	for _, name := range cloudOutletEnumerators {
		calls, exists := 0, false
		for fn, n := range outletCalls {
			if sameFunction(fn, name) {
				calls += n
				exists = true
			}
		}
		switch {
		case !exists:
			problems = append(problems, fmt.Sprintf(
				"no function named %s in the product code: update cloudOutletEnumerators", name))
		case calls == 0:
			problems = append(problems, fmt.Sprintf(
				"%s enumerates sessions without ListWithCloudOutlet(): a list that reaches the cloud must leave the delegated (local-only) sessions out", name))
		}
	}
	return problems
}

// TestProductCodeNeverCallsSessionList is the guard: no read of
// sessions.List() in the product code, and the three enumerations the design
// names go through ListWithCloudOutlet().
func TestProductCodeNeverCallsSessionList(t *testing.T) {
	var accesses []sessionListAccess
	outletCalls := map[string]int{}
	for _, source := range parseProductSource(t, packageSourceDir(t)) {
		found, calls := source.sessionEnumeration()
		accesses = append(accesses, found...)
		for fn, n := range calls {
			outletCalls[fn] += n
		}
	}
	for _, problem := range checkSessionEnumeration(accesses, outletCalls, sessionListExemptions) {
		t.Error(problem)
	}
	t.Logf("%d reads of a member named List in the product code, %d exempted; the named enumerators call ListWithCloudOutlet()",
		len(accesses), len(sessionListExemptions))
}

// TestSessionListGuardFlagsADirectListCall is the guard's proof on synthetic
// source: one call put back — as a call, a method value, or a method
// expression — must fail the check with its file and line, and a function
// that enumerates without ListWithCloudOutlet() must fail too.
func TestSessionListGuardFlagsADirectListCall(t *testing.T) {
	const clean = `package sample

func sendAllSessionStatus(b *B) {
	for _, s := range b.sessions.ListWithCloudOutlet() {
		_ = s
	}
}

func (b *B) handleACPQueryStatus() {
	_ = b.sessions.ListWithCloudOutlet()
}

func handlePermissionResponse(b *B) {
	_ = b.sessions.ListWithCloudOutlet()
}
`
	lineOf := func(source, text string) int {
		return 1 + strings.Count(source[:strings.Index(source, text)], "\n")
	}
	run := func(t *testing.T, leak string) []string {
		dir := t.TempDir()
		files := map[string]string{"clean.go": clean}
		if leak != "" {
			files["leak.go"] = leak
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}
		var accesses []sessionListAccess
		outletCalls := map[string]int{}
		for _, source := range parseProductSource(t, dir) {
			found, calls := source.sessionEnumeration()
			accesses = append(accesses, found...)
			for fn, n := range calls {
				outletCalls[fn] += n
			}
		}
		return checkSessionEnumeration(accesses, outletCalls, nil)
	}

	if problems := run(t, ""); len(problems) != 0 {
		t.Fatalf("the clean source must pass, got:\n%s", strings.Join(problems, "\n"))
	}
	cases := []struct{ name, leak, marker string }{
		{"a call put back", "package sample\n\nfunc leak(b *B) {\n\tfor _, s := range b.sessions.List() {\n\t\t_ = s\n\t}\n}\n", "b.sessions.List()"},
		{"a call in a package-level initializer", "package sample\n\nvar all = sessions.List()\n", "sessions.List()"},
		{"a method value", "package sample\n\nfunc leak(b *B) {\n\tlist := b.sessions.List\n\t_ = list\n}\n", "b.sessions.List\n"},
		{"a method expression", "package sample\n\nfunc leak(m *session.Manager) {\n\t(*session.Manager).List(m)\n}\n", ").List(m)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			problems := run(t, tc.leak)
			if len(problems) != 1 {
				t.Fatalf("want exactly one problem for the call put back, got %d:\n%s", len(problems), strings.Join(problems, "\n"))
			}
			for _, want := range []string{"sessions.List() is back", fmt.Sprintf("leak.go:%d", lineOf(tc.leak, tc.marker))} {
				if !strings.Contains(problems[0], want) {
					t.Errorf("the problem does not name %q:\n%s", want, problems[0])
				}
			}
		})
	}

	t.Run("an enumeration that forgets ListWithCloudOutlet fails", func(t *testing.T) {
		problems := run(t, "package sample\n\nfunc other(b *B) {\n\t_ = b.sessions.Count()\n}\n")
		if len(problems) != 0 {
			t.Fatalf("an untouched function must pass, got:\n%s", strings.Join(problems, "\n"))
		}
		dir := t.TempDir()
		source := strings.Replace(clean, "ListWithCloudOutlet()", "Count()", 1)
		if err := os.WriteFile(filepath.Join(dir, "clean.go"), []byte(source), 0o600); err != nil {
			t.Fatalf("write clean.go: %v", err)
		}
		var accesses []sessionListAccess
		outletCalls := map[string]int{}
		for _, parsed := range parseProductSource(t, dir) {
			found, calls := parsed.sessionEnumeration()
			accesses = append(accesses, found...)
			for fn, n := range calls {
				outletCalls[fn] += n
			}
		}
		problems = checkSessionEnumeration(accesses, outletCalls, nil)
		if len(problems) != 1 || !strings.Contains(problems[0], "sendAllSessionStatus enumerates sessions without ListWithCloudOutlet()") {
			t.Fatalf("want one problem naming sendAllSessionStatus, got:\n%s", strings.Join(problems, "\n"))
		}
	})
}
