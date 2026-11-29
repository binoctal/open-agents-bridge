package bridge

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// add-local-delegation 5.7 — guard over the permission answer points.
//
// Every place in this package's product code that builds a permission answer
// — a permission.Response handed to the permission handler, or a
// protocol.PermissionResponse written to a session — belongs to one of two
// classes:
//
//   - 会上报: it answers a cloud session, and the decision reaches the cloud
//     (a rule-engine outcome reports itself right there; an answer the cloud
//     sent in the first place has nothing left to report);
//   - 写本机记录: it answers a delegated session, and the decision goes into
//     the local delegation record. No such point lives in this package: the
//     delegation subsystem answers delegated sessions on its own
//     (internal/delegation/round.go, decide).
//
// A third class — an answer nobody reports and nobody records — is what this
// guard refuses. permissionAnswerSites is the explicit list; a construction
// point that is not on it fails the test with its location (规格「第三类答复点
// 被守卫拦下」). TestEveryLocalPermissionOutcomeIsReported, unchanged, covers
// the first class from the other side.

// The two classes a permission answer point belongs to.
const (
	answerReportsToCloud = "会上报"
	answerWritesRecord   = "写本机记录"
)

// permissionAnswerTypes are the types a permission answer is built as:
// import path -> type name.
var permissionAnswerTypes = map[string]string{
	"github.com/binoctal/open-agents-bridge/internal/permission": "Response",
	"github.com/binoctal/open-agents-bridge/internal/protocol":   "PermissionResponse",
}

// permissionAnswerSite is one entry of the explicit list. file and fn name
// the function the point sits in (fn is the bare name, any receiver; "" is
// a package-level initializer); nth counts the constructions of that function
// in source order, starting at 1.
type permissionAnswerSite struct {
	file string
	fn   string
	nth  int
	what string
	why  string
}

// permissionAnswerSites lists every permission answer point of the product
// code. Keep it exact: a point that is missing fails the test, and so does an
// entry whose point is gone.
var permissionAnswerSites = []permissionAnswerSite{
	{file: "command_alerts.go", fn: "handlePermissionRequest", nth: 1, what: answerReportsToCloud,
		why: "the rule engine allowed the request; reportPermissionDecision runs in the same case"},
	{file: "command_alerts.go", fn: "handlePermissionRequest", nth: 2, what: answerReportsToCloud,
		why: "the rule engine blocked the request; reportPermissionDecision runs in the same case"},
	{file: "bridge.go", fn: "handlePermissionResponse", nth: 1, what: answerReportsToCloud,
		why: "the answer the cloud sent (permission:response), handed to the permission handler: the decision is the cloud's own"},
	{file: "bridge.go", fn: "handlePermissionResponse", nth: 2, what: answerReportsToCloud,
		why: "the answer the cloud sent, written to the session that asked — only cloud sessions register in permSessionMap"},
	{file: "bridge.go", fn: "handlePermissionResponse", nth: 3, what: answerReportsToCloud,
		why: "the answer the cloud sent, broadcast to the sessions that have a cloud outlet (ListWithCloudOutlet)"},
}

// permissionAnswerFound is one construction point found in the product code.
type permissionAnswerFound struct {
	file string
	fn   string
	nth  int
	line int
	form string
	text string
	pos  token.Pos
}

// productSource is one non-test Go file of this package, parsed.
type productSource struct {
	name string
	fset *token.FileSet
	file *ast.File
	src  []byte
}

// packageSourceDir is the directory of this package's source, found from
// this file: the guards must not depend on the working directory (a replay
// test changes it).
func packageSourceDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed for the package source dir")
	}
	return filepath.Dir(thisFile)
}

// parseProductSource parses every non-test Go file of dir.
func parseProductSource(t *testing.T, dir string) []productSource {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []productSource
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", filepath.Join(dir, name), err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", filepath.Join(dir, name), err)
		}
		out = append(out, productSource{name: name, fset: fset, file: file, src: src})
	}
	if len(out) == 0 {
		t.Fatalf("no product Go file under %s", dir)
	}
	return out
}

// snippet returns the source of n on one line, cut to 200 runes.
func (p productSource) snippet(n ast.Node) string {
	from, to := p.fset.Position(n.Pos()).Offset, p.fset.Position(n.End()).Offset
	if from < 0 || to > len(p.src) || from >= to {
		return ""
	}
	text := strings.Join(strings.Fields(string(p.src[from:to])), " ")
	if r := []rune(text); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return text
}

// functionLabel names a top-level function the way the lists do when the
// receiver is dropped: "Bridge.handlePermissionResponse".
func functionLabel(decl *ast.FuncDecl) string {
	if decl.Recv != nil && len(decl.Recv.List) > 0 {
		if base, ok := receiverIdent(decl.Recv.List[0].Type); ok {
			return base + "." + decl.Name.Name
		}
	}
	return decl.Name.Name
}

func receiverIdent(expr ast.Expr) (string, bool) {
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Name, true
	case *ast.StarExpr:
		return receiverIdent(x.X)
	case *ast.ParenExpr:
		return receiverIdent(x.X)
	case *ast.IndexExpr:
		return receiverIdent(x.X)
	}
	return "", false
}

// answerTypeName tells whether a type expression is one of the two answer
// types: through the file's imports, through an alias of one of them, or
// through a dot import.
func answerTypeName(expr ast.Expr, imports map[string]string, dots map[string]bool, aliases map[string]bool) bool {
	switch x := expr.(type) {
	case *ast.ParenExpr:
		return answerTypeName(x.X, imports, dots, aliases)
	case *ast.SelectorExpr:
		pkg, ok := x.X.(*ast.Ident)
		if !ok {
			return false
		}
		name, isAnswer := permissionAnswerTypes[imports[pkg.Name]]
		return isAnswer && name == x.Sel.Name
	case *ast.Ident:
		if aliases[x.Name] {
			return true
		}
		for path := range dots {
			if name, isAnswer := permissionAnswerTypes[path]; isAnswer && name == x.Name {
				return true
			}
		}
	}
	return false
}

// permissionAnswers finds every construction of an answer type in the file:
// a composite literal (with or without &), new(T), a conversion T(x), and a
// zero value declared to be filled in later.
func (p productSource) permissionAnswers() []permissionAnswerFound {
	imports := map[string]string{}
	dots := map[string]bool{}
	for _, spec := range p.file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		switch {
		case spec.Name == nil:
			imports[pathpkg.Base(path)] = path
		case spec.Name.Name == ".":
			dots[path] = true
		case spec.Name.Name != "_":
			imports[spec.Name.Name] = path
		}
	}
	// An alias of an answer type is an answer type under another name.
	aliases := map[string]bool{}
	for _, decl := range p.file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			typeSpec := spec.(*ast.TypeSpec)
			if typeSpec.Assign.IsValid() && answerTypeName(typeSpec.Type, imports, dots, nil) {
				aliases[typeSpec.Name.Name] = true
			}
		}
	}

	isAnswer := func(expr ast.Expr) bool { return answerTypeName(expr, imports, dots, aliases) }
	var out []permissionAnswerFound
	add := func(fn, form string, n ast.Node) {
		out = append(out, permissionAnswerFound{
			file: p.name,
			fn:   fn,
			line: p.fset.Position(n.Pos()).Line,
			form: form,
			text: p.snippet(n),
			pos:  n.Pos(),
		})
	}
	visit := func(fn string, root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if x.Type != nil && isAnswer(x.Type) {
					add(fn, "composite literal", x)
				}
			case *ast.CallExpr:
				if len(x.Args) != 1 {
					break
				}
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" {
					if isAnswer(x.Args[0]) {
						add(fn, "new()", x)
					}
				} else if isAnswer(x.Fun) {
					add(fn, "conversion", x)
				}
			case *ast.ValueSpec:
				if x.Type != nil && isAnswer(x.Type) {
					add(fn, "zero value", x)
				}
			}
			return true
		})
	}
	for _, decl := range p.file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Body != nil {
				visit(functionLabel(decl), decl.Body)
			}
		case *ast.GenDecl:
			if decl.Tok != token.VAR {
				continue
			}
			for _, spec := range decl.Specs {
				values := spec.(*ast.ValueSpec)
				if values.Type != nil && isAnswer(values.Type) {
					add("", "zero value", values)
				}
				for _, value := range values.Values {
					visit("", value)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pos < out[j].pos })
	perFunction := map[string]int{}
	for i := range out {
		perFunction[out[i].fn]++
		out[i].nth = perFunction[out[i].fn]
	}
	return out
}

// sameFunction tells whether a found point sits in the listed function.
func sameFunction(found, listed string) bool {
	return found == listed || strings.HasSuffix(found, "."+listed)
}

// checkPermissionAnswerSites compares what the product code builds with the
// explicit list. It returns one problem per unlisted point, per entry whose
// class is missing, and per entry whose point is gone.
func checkPermissionAnswerSites(found []permissionAnswerFound, listed []permissionAnswerSite) []string {
	var problems []string
	used := make([]bool, len(listed))
	for _, point := range found {
		hit := -1
		for i, site := range listed {
			if !used[i] && site.file == point.file && site.nth == point.nth && sameFunction(point.fn, site.fn) {
				hit = i
				break
			}
		}
		if hit < 0 {
			problems = append(problems, fmt.Sprintf(
				"permission answer point not on the list — 第三类答复点被守卫拦下: %s:%d in %s [#%d]\n"+
					"\t%s %s\n"+
					"\tEvery answer is either reported to the cloud (%s) or written to the local delegation record (%s). "+
					"Add the point to permissionAnswerSites with its class once it is one of the two.",
				point.file, point.line, point.fn, point.nth, point.form, point.text,
				answerReportsToCloud, answerWritesRecord))
			continue
		}
		used[hit] = true
		if listed[hit].what != answerReportsToCloud && listed[hit].what != answerWritesRecord {
			problems = append(problems, fmt.Sprintf(
				"permissionAnswerSites: %s %s [#%d] is listed as %q, which is neither %q nor %q",
				listed[hit].file, listed[hit].fn, listed[hit].nth, listed[hit].what,
				answerReportsToCloud, answerWritesRecord))
		}
	}
	for i, site := range listed {
		if !used[i] {
			problems = append(problems, fmt.Sprintf(
				"permissionAnswerSites lists %s %s [#%d] (%s), but that construction point no longer exists — update the list",
				site.file, site.fn, site.nth, site.what))
		}
	}
	return problems
}

// TestPermissionAnswerPointsAreOnTheList is the guard: every permission
// answer point of the product code is on the explicit list, with its class.
func TestPermissionAnswerPointsAreOnTheList(t *testing.T) {
	var found []permissionAnswerFound
	for _, source := range parseProductSource(t, packageSourceDir(t)) {
		found = append(found, source.permissionAnswers()...)
	}
	if len(found) == 0 {
		t.Fatal("no permission answer point found in the product code: the guard is not reading the package")
	}
	for _, problem := range checkPermissionAnswerSites(found, permissionAnswerSites) {
		t.Error(problem)
	}
	t.Logf("%d permission answer points in the product code, %d on the list", len(found), len(permissionAnswerSites))
}

// TestPermissionAnswerGuardFlagsAnUnlistedPoint is the red proof the task
// asks for, on synthetic source so the product code stays as it is: one
// listed point, then one more in every form the guard knows. Each extra point
// must fail the check with its file and line.
func TestPermissionAnswerGuardFlagsAnUnlistedPoint(t *testing.T) {
	const header = `package sample

import (
	"github.com/binoctal/open-agents-bridge/internal/permission"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

`
	const listedPoint = `func answerCloud(id string, approve bool) {
	resolve(permission.Response{ID: id, Approved: approve})
}
`
	listed := []permissionAnswerSite{{file: "a.go", fn: "answerCloud", nth: 1, what: answerReportsToCloud, why: "listed"}}
	lineOf := func(source, text string) int {
		return 1 + strings.Count(source[:strings.Index(source, text)], "\n")
	}
	scan := func(t *testing.T, files map[string]string) []permissionAnswerFound {
		dir := t.TempDir()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}
		var found []permissionAnswerFound
		for _, source := range parseProductSource(t, dir) {
			found = append(found, source.permissionAnswers()...)
		}
		return found
	}

	cases := []struct {
		name   string
		source string // b.go, the file with the extra point
		marker string // a fragment on the line the failure must name
	}{
		{"composite literal behind a pointer",
			header + "func sneak(id string) {\n\tvar _ = &permission.Response{ID: id, Approved: true}\n}\n",
			"&permission.Response{"},
		{"protocol form nested in a message",
			header + "func sneak(id string) {\n\tvar _ = protocol.Message{Content: protocol.PermissionResponse{ID: id, OptionID: \"allow\"}}\n}\n",
			"protocol.PermissionResponse{"},
		{"new",
			header + "func sneak() {\n\tvar _ = new(permission.Response)\n}\n",
			"new(permission.Response)"},
		{"conversion",
			header + "func sneak(other protocol.PermissionResponse) {\n\tvar _ = protocol.PermissionResponse(other)\n}\n",
			"protocol.PermissionResponse(other)"},
		{"zero value filled in later",
			header + "var solo permission.Response\n",
			"var solo permission.Response"},
		{"a method on a pointer receiver",
			header + "func (b *B) sneak() {\n\tb.session.Protocol.SendMessage(protocol.Message{Content: protocol.PermissionResponse{}})\n}\n",
			"protocol.PermissionResponse{}"},
		{"package-level initializer",
			header + "var fallback = protocol.PermissionResponse{OptionID: \"allow\"}\n",
			"var fallback"},
		{"an alias of the answer type",
			"package sample\n\nimport \"github.com/binoctal/open-agents-bridge/internal/protocol\"\n\ntype answer = protocol.PermissionResponse\n\nfunc sneak(id string) {\n\tvar _ = answer{ID: id}\n}\n",
			"answer{ID: id}"},
		{"a dot import",
			"package sample\n\nimport . \"github.com/binoctal/open-agents-bridge/internal/protocol\"\n\nfunc sneak(id string) {\n\tvar _ = PermissionResponse{ID: id}\n}\n",
			"PermissionResponse{ID: id}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			found := scan(t, map[string]string{"a.go": header + listedPoint, "b.go": tc.source})
			problems := checkPermissionAnswerSites(found, listed)
			if len(problems) != 1 {
				t.Fatalf("want exactly one problem for the unlisted point, got %d:\n%s", len(problems), strings.Join(problems, "\n"))
			}
			for _, want := range []string{"第三类答复点被守卫拦下", fmt.Sprintf("b.go:%d", lineOf(tc.source, tc.marker))} {
				if !strings.Contains(problems[0], want) {
					t.Errorf("the problem does not name %q:\n%s", want, problems[0])
				}
			}
		})
	}

	t.Run("a listed point alone passes", func(t *testing.T) {
		found := scan(t, map[string]string{"a.go": header + listedPoint})
		if problems := checkPermissionAnswerSites(found, listed); len(problems) != 0 {
			t.Fatalf("a listed point must pass, got:\n%s", strings.Join(problems, "\n"))
		}
	})
	t.Run("an entry whose point is gone fails", func(t *testing.T) {
		found := scan(t, map[string]string{"a.go": header})
		problems := checkPermissionAnswerSites(found, listed)
		if len(problems) != 1 || !strings.Contains(problems[0], "no longer exists") {
			t.Fatalf("want one stale-entry problem, got:\n%s", strings.Join(problems, "\n"))
		}
	})
	t.Run("an entry without a class fails", func(t *testing.T) {
		found := scan(t, map[string]string{"a.go": header + listedPoint})
		unclassified := []permissionAnswerSite{{file: "a.go", fn: "answerCloud", nth: 1, what: "", why: "?"}}
		problems := checkPermissionAnswerSites(found, unclassified)
		if len(problems) != 1 || !strings.Contains(problems[0], answerReportsToCloud) {
			t.Fatalf("want one missing-class problem, got:\n%s", strings.Join(problems, "\n"))
		}
	})
}
