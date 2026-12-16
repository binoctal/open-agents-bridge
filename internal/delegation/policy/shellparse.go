package policy

import (
	"errors"
	"strings"
)

// judgeCommand applies the command rules of D11 to one command line. It
// returns "" when the command may run and the denial text otherwise.
//
// A command passes only when every simple command of it — each member of a
// pipeline, each side of &&, || and ; — passes all four rules:
//
//  1. It parses. No variable or command substitution, no process
//     substitution, no here-document, no brace grouping, no eval, exec or
//     source, no job put in the background.
//  2. Its executable is on the allow-list (tools.go).
//  3. Every path-like argument and every redirect target lies inside the
//     workspace or is /dev/null.
//  4. It is not on the hard-deny list.
//
// An unquoted glob is the one exception the parser can still bound: only as
// an argument of a read-only tool of tools.go, only when the literal prefix
// before its first glob character resolves inside the workspace, and never in
// a word that holds a .. segment. Redirect targets, executable names and the
// arguments of every other tool keep the old refusal.
//
// Whatever the parser is not sure about is refused.
func (rc *ruleContext) judgeCommand(command string) string {
	simples, reason := parseCommand(command)
	if reason != "" {
		return reason
	}
	for _, s := range simples {
		if reason := rc.judgeSimple(s); reason != "" {
			return reason
		}
	}
	return ""
}

// tokenKind tells a word from an operator and the two kinds of redirect.
type tokenKind uint8

const (
	tokWord     tokenKind = iota // text
	tokOp                        // text: | || && ;
	tokRedirect                  // text: the target; op: > >> < 2> 2>> 2<
	tokDup                       // a descriptor duplication such as 2>&1 or <&-; no file involved
)

type token struct {
	kind tokenKind
	text string
	op   string
	// globAt is the index in text of the first unquoted glob character, -1
	// when the word has none. Quoted or escaped glob characters are text and
	// do not count.
	globAt int
}

// simple is one simple command: its words and its file redirects. The glob
// indexes are parallel to the word and redirect lists.
type simple struct {
	words         []string
	wordGlobs     []int
	redirects     []string // redirect targets
	redirectGlobs []int
	writes        []string // the targets opened for writing (> and >>)
}

var errParse = errors.New("unparseable command")

// The forms refused for a reason the session can act on, each said in its own
// words: a session told only "unparseable" tends to retry the same form.
var (
	// errExpand: a variable, command or arithmetic substitution ($ or `).
	errExpand = errors.New("expansion")
	// errCompound: a subshell, a brace group, a background job.
	errCompound = errors.New("compound command")
)

// parseReason turns a lexing error into the denial the session reads.
func parseReason(err error) string {
	switch err {
	case errExpand:
		return reasonExpand
	case errCompound:
		return reasonCompound
	}
	return reasonParse
}

// parseCommand splits a command line into its simple commands.
func parseCommand(src string) ([]simple, string) {
	toks, err := lex(src)
	if err != nil {
		return nil, parseReason(err)
	}
	var simples []simple
	var current simple
	closed := true // the previous simple command is complete (nothing, or ended by ;)
	for _, tok := range toks {
		switch tok.kind {
		case tokWord:
			current.words = append(current.words, tok.text)
			current.wordGlobs = append(current.wordGlobs, tok.globAt)
			closed = false
		case tokRedirect:
			current.redirects = append(current.redirects, tok.text)
			current.redirectGlobs = append(current.redirectGlobs, tok.globAt)
			if tok.op != "<" {
				current.writes = append(current.writes, tok.text)
			}
			closed = false
		case tokDup:
			closed = false
		case tokOp:
			// A pipeline, && and || need a command on both sides; ; only
			// before it.
			if closed {
				return nil, reasonParse
			}
			simples = append(simples, current)
			current = simple{}
			closed = tok.text == ";"
		}
	}
	if closed {
		// Nothing at all: the empty line, or a ; with no command before it.
		// There is no executable to judge.
		if len(simples) == 0 {
			return nil, reasonParse
		}
		// A list may end with ; (`npm test;`). A dangling | && || and a
		// command that is only a redirect (`> file`) end with an empty simple
		// command, which judgeSimple refuses.
		return simples, ""
	}
	return append(simples, current), ""
}

// lex splits a command line into words, operators and redirects, removing
// quotes. It accepts the POSIX shell forms the policy can see through and
// refuses every other one.
func lex(src string) ([]token, error) {
	var toks []token
	i, n := 0, len(src)
	for i < n {
		c := src[i]
		switch {
		case c == ' ' || c == '\t':
			i++
		case c < 0x20 || c == 0x7f:
			// A newline is a second command; a carriage return or NUL hides one.
			return nil, errParse
		case c == '#':
			// Between two tokens a # starts a comment. It runs to the next
			// newline, not to the end of the string: a newline further on ends
			// the comment and starts another command. So the rest is looked at
			// before it is dropped.
			for j := i; j < n; j++ {
				if src[j] < 0x20 && src[j] != '\t' || src[j] == 0x7f {
					return nil, errParse
				}
			}
			return toks, nil
		case c == '|', c == '&', c == ';':
			two := i+1 < n
			next := byte(0)
			if two {
				next = src[i+1]
			}
			switch {
			case c == '|' && next == '|':
				toks = append(toks, token{kind: tokOp, text: "||"})
				i += 2
			case c == '&' && next == '&':
				toks = append(toks, token{kind: tokOp, text: "&&"})
				i += 2
			case c == '|', c == ';':
				// A lone | pipes; ; separates. Everything glued to them
				// (|& ;; &>) is a form the policy does not take.
				toks = append(toks, token{kind: tokOp, text: string(c)})
				i++
			case c == '&' && next != '>':
				// & alone puts a job in the background.
				return nil, errCompound
			default:
				// &> redirects both outputs, a bash-only form.
				return nil, errParse
			}
		case c == '>', c == '<', c >= '0' && c <= '9' && ioNumber(src, i) > 0:
			tok, next, err := lexRedirect(src, i)
			if err != nil {
				return nil, err
			}
			toks = append(toks, tok)
			i = next
		case c == '(', c == ')', c == '{', c == '}':
			// Subshells, process substitution and brace grouping.
			return nil, errCompound
		default:
			text, globAt, next, err := lexWord(src, i)
			if err != nil {
				return nil, err
			}
			toks = append(toks, token{kind: tokWord, text: text, globAt: globAt})
			i = next
		}
	}
	return toks, nil
}

// ioNumber returns the length of the file-descriptor number a redirect starts
// with at i, 0 when there is none: digits immediately followed by > or <.
func ioNumber(src string, i int) int {
	j := i
	for j < len(src) && src[j] >= '0' && src[j] <= '9' {
		j++
	}
	if j == i || j >= len(src) || (src[j] != '>' && src[j] != '<') {
		return 0
	}
	return j - i
}

// lexRedirect reads one redirect from i: >, >>, <, N>, N>> and N< with a
// target word, or a descriptor duplication (2>&1, <&-, >&2).
func lexRedirect(src string, i int) (token, int, error) {
	n := len(src)
	for i < n && src[i] >= '0' && src[i] <= '9' {
		i++
	}
	if i >= n {
		return token{}, 0, errParse
	}
	c := src[i]
	i++
	two := i < n && src[i] == c
	if two {
		i++
	}
	switch {
	case c == '<' && two:
		// << here-document, <<< here-string.
		return token{}, 0, errParse
	case i < n && src[i] == '&':
		// >&N <&N >&- <&-: the descriptor follows at once.
		i++
		if i < n && src[i] == '-' {
			return token{kind: tokDup}, i + 1, nil
		}
		start := i
		for i < n && src[i] >= '0' && src[i] <= '9' {
			i++
		}
		if i == start {
			return token{}, 0, errParse
		}
		return token{kind: tokDup}, i, nil
	case i < n && (src[i] == '>' || src[i] == '|' || src[i] == '<'):
		// <> >| >>> and the like.
		return token{}, 0, errParse
	}
	// The target is the next word.
	for i < n && (src[i] == ' ' || src[i] == '\t') {
		i++
	}
	if i >= n || src[i] == '#' {
		// Nothing there, or a comment: in the shell both leave the redirect
		// without a target.
		return token{}, 0, errParse
	}
	target, globAt, next, err := lexWord(src, i)
	if err != nil {
		return token{}, 0, err
	}
	if target == "" {
		return token{}, 0, errParse
	}
	op := string(c)
	if two {
		op += string(c)
	}
	return token{kind: tokRedirect, text: target, op: op, globAt: globAt}, next, nil
}

// lexWord reads one word from i with its quotes removed. The second result
// is the index of the first unquoted glob character in the finished word,
// -1 when there is none.
//
// Three states are told apart, the way the shell does: outside quotes, inside
// single quotes, inside double quotes. A word ends only outside quotes. In
// single quotes everything is literal. Inside double quotes `'` is an
// ordinary character, and a backslash is kept unless it precedes " \ $ or `.
// Outside quotes a backslash makes any character literal.
//
// Variable and command substitution ($ and `), a control character and an
// unquoted parenthesis or brace are refused wherever they appear: the policy
// cannot see what they turn into. An unquoted glob character is kept in the
// word and reported; whether the word may run is decided once the command is
// known.
func lexWord(src string, i int) (string, int, int, error) {
	var b strings.Builder
	globAt := -1
	n := len(src)
	const (
		bare = iota
		single
		double
	)
	quote := bare
	for i < n {
		c := src[i]
		if (c < 0x20 && c != ' ' && c != '\t') || c == 0x7f {
			return "", 0, 0, errParse
		}
		switch quote {
		case single:
			if c == '\'' {
				quote = bare
			} else {
				b.WriteByte(c)
			}
			i++
		case double:
			switch c {
			case '"':
				quote = bare
				i++
			case '\\':
				if i+1 >= n {
					return "", 0, 0, errParse
				}
				if strings.IndexByte("\"\\$`", src[i+1]) >= 0 {
					// Bash drops the backslash; the policy drops it too.
					b.WriteByte(src[i+1])
				} else {
					// Bash keeps both; the policy keeps both.
					b.WriteByte(c)
					b.WriteByte(src[i+1])
				}
				i += 2
			case '$', '`':
				return "", 0, 0, errExpand
			default:
				b.WriteByte(c)
				i++
			}
		default:
			switch {
			case c == '\'':
				quote = single
				i++
			case c == '"':
				quote = double
				i++
			case c == '\\':
				if i+1 >= n {
					return "", 0, 0, errParse
				}
				b.WriteByte(src[i+1])
				i += 2
			case c == ' ', c == '\t', c == '|', c == '&', c == ';', c == '<', c == '>':
				return b.String(), globAt, i, nil
			case c == '$', c == '`':
				return "", 0, 0, errExpand
			case c == '(', c == ')', c == '{', c == '}':
				return "", 0, 0, errCompound
			case c == '*', c == '?', c == '[':
				if globAt < 0 {
					globAt = b.Len()
				}
				b.WriteByte(c)
				i++
			default:
				b.WriteByte(c)
				i++
			}
		}
	}
	if quote != bare {
		return "", 0, 0, errParse
	}
	return b.String(), globAt, i, nil
}

// shellKeywords are reserved words of the shell. In command position they
// start a compound command, which the policy does not take.
var shellKeywords = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "fi": true, "for": true,
	"while": true, "until": true, "do": true, "done": true, "case": true, "esac": true,
	"in": true, "function": true, "select": true, "time": true, "coproc": true,
	"[[": true, "]]": true, "((": true, "))": true, "!": true, "{": true, "}": true,
}

// hasDotDotSegment reports whether a path holds a .. segment. In a globbed
// word one is refused even when the written prefix still resolves inside the
// workspace: expansion can put it below a deeper directory first, from where
// it climbs out.
func hasDotDotSegment(path string) bool {
	for _, part := range splitComponents(path) {
		if part == ".." {
			return true
		}
	}
	return false
}

// judgeSimple applies the four rules to one simple command.
func (rc *ruleContext) judgeSimple(s simple) string {
	if len(s.words) == 0 {
		return reasonParse
	}
	// Rule 3, redirects: a target outside the workspace writes or reads there.
	// An unquoted glob in a target stays refused even when its prefix is
	// inside the workspace, because expansion could turn one written name into
	// several.
	for i, target := range s.redirects {
		if s.redirectGlobs[i] >= 0 {
			return reasonGlob
		}
		if !rc.inside(target) {
			return reasonPath
		}
	}
	// Inside the workspace a few paths are not the session's to write either.
	for _, target := range s.writes {
		if reason := rc.writeReason(target); reason != "" {
			return reason
		}
	}
	name := s.words[0]
	if shellKeywords[name] {
		return reasonCompound
	}
	if isAssignment(name) {
		// `FOO=bar cmd` looks like a command with one word more and hides
		// what the command is configured with.
		return reasonAssign
	}
	args := s.words[1:]
	if s.wordGlobs[0] >= 0 {
		// A globbed executable name is not tied to one judged executable.
		return reasonGlob
	}
	pathExecutable := strings.Contains(name, "/")
	rule := toolRules[name]
	if pathExecutable || rule != nil {
		for i, arg := range args {
			word := i + 1
			if s.wordGlobs[word] < 0 {
				continue
			}
			if pathExecutable || !readOnlyToolNames[name] {
				return reasonGlob
			}
			if hasDotDotSegment(arg) {
				return reasonPath
			}
			// The one relaxation of rule 1: a read-only tool may receive an
			// unquoted glob when the literal prefix before its first glob
			// character still resolves inside the workspace. An empty prefix is
			// the workspace itself, which inside does not take as a written path.
			// This prefix model cannot see the escape where expansion first
			// matches a top-level symlink that points outside the workspace. That
			// known boundary assumes the bridge created the workspace and no such
			// top-level link is present.
			prefix := arg[:s.wordGlobs[word]]
			if prefix == "" {
				prefix = "."
			}
			if !rc.inside(prefix) {
				return reasonPath
			}
		}
	}
	// An executable written with a path runs whatever file that is.
	if pathExecutable {
		return rc.judgePathExecutable(name, args)
	}
	if rule == nil {
		// Rule 4: not on the allow-list. The hard-deny list only picks the
		// reason, so that the executor learns what to do instead.
		return denyReason(name)
	}
	return rule(rc, args)
}

// judgePathExecutable judges an executable written with a path. The only ones
// allowed are the project's own build and test tools below node_modules/.bin;
// any other path runs code the command rules never see.
func (rc *ruleContext) judgePathExecutable(name string, args []string) string {
	if !rc.inside(name) {
		return reasonPath
	}
	if !underNodeModulesBin(name) {
		return reasonNotListed
	}
	return rc.judgeBinExecutable(name, args)
}

// underNodeModulesBin reports whether the written path names something below
// a node_modules/.bin directory.
func underNodeModulesBin(path string) bool {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == "node_modules" && parts[i+1] == ".bin" {
			return true
		}
	}
	return false
}

// judgeArgs applies rule 3 to arguments of a tool without a rule of its own:
// every operand and every option value is resolved and must lie inside the
// workspace.
//
// A bare value is relative to the working directory, which is the workspace,
// so it leads out only through a symlink of its own — which is why it is
// resolved too, not only the values that look like paths. An option with a
// path glued to it (-I../x, -f~/x) is refused rather than guessed apart;
// --name=value and -x=value are judged by their value.
func (rc *ruleContext) judgeArgs(args []string) string {
	for _, a := range args {
		switch {
		case a == "" || a == "-" || a == "--":
		case strings.HasPrefix(a, "--"):
			if reason := rc.judgeOperand(strings.TrimPrefix(a, "--")); reason != "" {
				return reason
			}
		case strings.HasPrefix(a, "-"):
			if reason := rc.judgeShortOption(a); reason != "" {
				return reason
			}
		default:
			if reason := rc.judgeOperand(a); reason != "" {
				return reason
			}
		}
	}
	return ""
}

// judgeShortOption judges -xyz and -x=value. A short option takes at most one
// character of value glued to it (-d/ and -t: of cut); anything longer that
// is shaped like a path is a value the policy cannot tell from the option.
func (rc *ruleContext) judgeShortOption(a string) string {
	name, value, hasValue := strings.Cut(strings.TrimPrefix(a, "-"), "=")
	oneCharacter := len(name) == 2 && !hasValue
	if pathLike(name) && !(oneCharacter && name[1] == '/') {
		return reasonFlag
	}
	if hasValue {
		if !rc.inside(value) {
			return reasonPath
		}
		return ""
	}
	if oneCharacter && name[1] != '/' && !rc.inside(name[1:]) {
		// -fx with x a symlink of the workspace that points out of it.
		return reasonPath
	}
	return ""
}

// judgeOperand judges a plain argument, or an assignment NAME=value: both
// halves may be a path.
func (rc *ruleContext) judgeOperand(a string) string {
	if name, value, found := strings.Cut(a, "="); found {
		if reason := rc.judgePath(name); reason != "" {
			return reason
		}
		a = value
	}
	return rc.judgePath(a)
}

// judgePath resolves one written argument and requires it to lie inside the
// workspace or to be /dev/null. A bare name is resolved as well as a path:
// a symlink in the workspace that points out of it carries no slash.
func (rc *ruleContext) judgePath(p string) string {
	if p == "" || p == "-" {
		return ""
	}
	if !rc.inside(p) {
		return reasonPath
	}
	return ""
}

// pathLike reports whether a written argument is shaped like a path: absolute,
// home-relative, `..`, or holding a directory separator. ./x and ../x hold one.
func pathLike(p string) bool {
	if p == "" {
		return false
	}
	return strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") || p == ".." || strings.Contains(p, "/")
}
