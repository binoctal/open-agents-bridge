package policy

import "strings"

// sed and awk are small languages. Their read-only use — selecting and
// reshaping lines — is what a verification command needs; each also has
// commands that read a file, write one, or run a program. The two scanners
// below accept the former and refuse the latter, and refuse whatever they do
// not recognise.

// judgeSed refuses -i and -f, and lets only scripts made of commands that
// neither read a file, nor write one, nor run anything. The file operands are
// judged by the path rule.
func judgeSed(rc *ruleContext, args []string) string {
	var scripts []string
	optionValue := map[int]bool{} // argument indexes that are the separate value of an option
	expressed, inPlace := false, false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		if strings.HasPrefix(a, "--") {
			name, value, attached := optionName(a)
			switch {
			case abbreviates(name, "expression"):
				expressed = true
				if attached {
					scripts = append(scripts, value)
				} else if i+1 < len(args) {
					scripts = append(scripts, args[i+1])
					optionValue[i+1] = true
				} else {
					return reasonFlag
				}
			case abbreviates(name, "file"):
				// A script read from a file is not seen by the scanner.
				return reasonFlag
			case abbreviates(name, "in-place"):
				inPlace = true
			}
			continue
		}
		cluster := shortCluster(a)
		switch {
		case strings.HasPrefix(cluster, "e"):
			expressed = true
			if len(cluster) > 1 {
				scripts = append(scripts, cluster[1:])
			} else if i+1 < len(args) {
				scripts = append(scripts, args[i+1])
				optionValue[i+1] = true
			} else {
				return reasonFlag
			}
		case strings.ContainsAny(cluster, "i"):
			// -i, -i.bak, also glued into a cluster (-ni).
			inPlace = true
		default:
			// Only the flags that change how text is read and printed are
			// taken: -n -E -r -s -u -z -l -U. A script read from a file (-f)
			// and anything else is refused. e glued into the cluster
			// (-ne PATTERN) makes the pattern the first operand, which is
			// where the script is looked for below.
			if strings.Trim(cluster, "nErsuzlUe") != "" {
				return reasonFlag
			}
		}
	}
	if inPlace {
		return reasonInPlace
	}
	// Without -e the first operand is the script; every other operand a file.
	for i, a := range args {
		if optionValue[i] || strings.HasPrefix(a, "-") {
			continue
		}
		if !expressed && len(scripts) == 0 {
			scripts = append(scripts, a)
		} else if reason := rc.judgeOperand(a); reason != "" {
			return reason
		}
	}
	for _, script := range scripts {
		if !sedScriptOK(script) {
			return reasonFlag
		}
	}
	return ""
}

// sedScriptOK reports whether a sed script consists only of commands that
// neither read a file, nor write one, nor run anything: selecting and moving
// lines, printing, substituting, transliterating, branching, blocks and
// comments. r w e R W a i c, the w W e flags of s, and anything the scanner
// does not know are refused.
func sedScriptOK(script string) bool {
	i, n := 0, len(script)
	for i < n {
		switch c := script[i]; {
		case c == ' ', c == '\t', c == ';', c == '}':
			i++
		case c == '#':
			// A comment runs to the end of the script.
			return true
		case c == '{':
			i++
		default:
			if strings.ContainsRune("0123456789$/\\", rune(c)) {
				next, ok := sedAddress(script, i)
				if !ok {
					return false
				}
				i = next
				if i < n && script[i] == ',' {
					i++
					// A second address may also count (GNU sed): +N lines on,
					// or every N-th line from here.
					if i < n && (script[i] == '+' || script[i] == '~') {
						i++
						if i >= n || script[i] < '0' || script[i] > '9' {
							return false
						}
						i = sedDigits(script, i)
					} else {
						next, ok = sedAddress(script, i)
						if !ok {
							return false
						}
						i = next
					}
				}
			}
			// Blanks may stand between an address, its ! and the command.
			i = skipSpaces(script, i)
			if i < n && script[i] == '!' {
				i++
				i = skipSpaces(script, i)
			}
			if i >= n {
				return false
			}
			i++
			switch script[i-1] {
			case 'd', 'D', 'n', 'N', 'p', 'P', 'g', 'G', 'h', 'H', 'x', 'z', '=', 'F', 'Z', '{', '}':
			case 'l', 'q', 'Q':
				// l takes an optional line length, q and Q an exit code.
				i = sedDigits(script, i)
			case ':', 'v', 'b', 't', 'T':
				// A label, a version requirement, a branch: its name runs to
				// ; (GNU sed) or to the end of the script. More commands may
				// follow the ;, so the scan goes on there. A # in the name is
				// not taken.
				for i < n && script[i] != ';' && script[i] != '#' {
					i++
				}
				if i < n && script[i] == '#' {
					return false
				}
			case 'y':
				i = skipSpaces(script, i)
				if i >= n {
					return false
				}
				delim := script[i]
				i++
				for field := 0; field < 2; field++ {
					i = sedField(script, i, delim)
					if i >= n {
						return false
					}
					i++
				}
			case 's':
				i = skipSpaces(script, i)
				if i >= n {
					return false
				}
				delim := script[i]
				i++
				// The pattern and the replacement, each up to its delimiter.
				for field := 0; field < 2; field++ {
					i = sedField(script, i, delim)
					if i >= n {
						return false
					}
					i++
				}
				// The flags follow the replacement's delimiter and have no
				// closing delimiter of their own (GNU sed 4.9: `s/a/b` is
				// unterminated, `s/a/b/e` runs the result as a command, `s/a/b/
				// g e` and `s/a/b/gw out` work too). Blanks may separate them;
				// ; and } end them. Only the ones that neither write a file
				// nor run anything are taken.
				for i < n {
					switch c := script[i]; {
					case c == ' ', c == '\t', c == 'g', c == 'i', c == 'I', c == 'm', c == 'M', c == 'p',
						c >= '0' && c <= '9':
						i++
					case c == ';', c == '}':
						// The loop reads on there.
					default:
						return false
					}
					if i >= n || script[i] == ';' || script[i] == '}' {
						break
					}
				}
			default:
				return false
			}
		}
	}
	return true
}

// sedAddress parses one address from i: a line number, $, /regular
// expression/, or \c regular expression c. After an address, GNU sed's I and
// M modifiers may follow.
func sedAddress(script string, i int) (int, bool) {
	if i >= len(script) {
		return i, false
	}
	switch c := script[i]; {
	case c >= '0' && c <= '9':
		return sedDigits(script, i), true
	case c == '$':
		return i + 1, true
	case c == '/', c == '\\':
		delim := c
		i++
		if c == '\\' {
			if i >= len(script) {
				return i, false
			}
			delim = script[i]
			i++
		}
		i = sedField(script, i, delim)
		if i >= len(script) {
			return i, false
		}
		i++
		for i < len(script) && (script[i] == 'I' || script[i] == 'M') {
			i++
		}
		return i, true
	}
	return i, false
}

// sedField returns the index of the next unescaped delimiter from i, or the
// end of the script.
func sedField(script string, i int, delim byte) int {
	for i < len(script) && script[i] != delim {
		if script[i] == '\\' {
			i++
		}
		i++
	}
	return i
}

// sedDigits returns the index after the run of digits from i.
func sedDigits(script string, i int) int {
	for i < len(script) && script[i] >= '0' && script[i] <= '9' {
		i++
	}
	return i
}

// skipSpaces returns the index after the blanks from i.
func skipSpaces(script string, i int) int {
	for i < len(script) && (script[i] == ' ' || script[i] == '\t') {
		i++
	}
	return i
}

// awkDeniedWords are the words through which an awk program reaches outside
// its records: system runs a command, getline reads a pipe or a file, ENVIRON
// is the environment, ARGV and ARGC decide which files are read, SYMTAB and
// FUNCTAB reach the same tables by another door.
var awkDeniedWords = set("system", "getline", "ENVIRON", "ARGV", "ARGC", "SYMTAB", "FUNCTAB")

// awkKeywords are the reserved words after which a regular expression may
// start, so that a / does not divide.
var awkKeywords = set("BEGIN", "END", "BEGINFILE", "ENDFILE", "function", "func", "if", "else", "while", "for", "do", "break", "continue", "next", "nextfile", "exit", "return", "delete", "in", "case", "switch", "default")

// awkBuiltins are the built-in variables. After them a / divides; after any
// other word the scanner does not decide, because the word might be a keyword
// it does not know.
var awkBuiltins = set("NR", "NF", "FS", "OFS", "RS", "ORS", "FILENAME", "FNR", "SUBSEP", "RSTART", "RLENGTH", "CONVFMT", "OFMT", "RT", "FPAT")

// judgeAwk refuses the options that read a program from elsewhere, include a
// library, or profile into a file, and lets only programs the scanner accepts.
// The file operands are judged by the path rule.
func judgeAwk(rc *ruleContext, args []string) string {
	var programs []string
	optionValue := map[int]bool{} // argument indexes that are the separate value of an option
	sourced := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		if strings.HasPrefix(a, "--") {
			name, value, attached := optionName(a)
			switch {
			case abbreviates(name, "source"):
				sourced = true
				if attached {
					programs = append(programs, value)
				} else if i+1 < len(args) {
					programs = append(programs, args[i+1])
					optionValue[i+1] = true
				} else {
					return reasonFlag
				}
			case abbreviates(name, "assign"), abbreviates(name, "field-separator"):
				if !attached && i+1 < len(args) {
					optionValue[i+1] = true
				}
			case abbreviates(name, "file"), abbreviates(name, "include"), abbreviates(name, "lib"),
				abbreviates(name, "load"), abbreviates(name, "profile"), abbreviates(name, "pretty-print"),
				abbreviates(name, "debug"), abbreviates(name, "dump-variables"), abbreviates(name, "exec"),
				abbreviates(name, "eval"):
				// A program read from a file, an included library, a profile
				// written to a file, a debugger. --eval is refused with the
				// rest: -e is the one form in which the scanner sees a program.
				return reasonFlag
			}
			continue
		}
		cluster := shortCluster(a)
		switch cluster[0] {
		case 'e':
			sourced = true
			if len(cluster) > 1 {
				programs = append(programs, cluster[1:])
			} else if i+1 < len(args) {
				programs = append(programs, args[i+1])
				optionValue[i+1] = true
			} else {
				return reasonFlag
			}
		case 'F', 'v':
			if len(cluster) == 1 && i+1 < len(args) {
				optionValue[i+1] = true
			}
		default:
			// Only the flags that change how text is read and printed are
			// taken. Everything else is refused: a program or a library read
			// from a file (-f -i -l -E -D), a debugger (-d), a profile or a
			// pretty-print written to a file (-p -o), the vendor extensions
			// (-W).
			if strings.Trim(cluster, "bcCghkLMnNrst") != "" && cluster != "mf" && cluster != "mv" {
				return reasonFlag
			}
		}
	}
	// Without --source or -e the first operand is the program, the others
	// are files.
	for i, a := range args {
		if optionValue[i] || strings.HasPrefix(a, "-") {
			continue
		}
		if !sourced && len(programs) == 0 {
			programs = append(programs, a)
		} else if reason := rc.judgeOperand(a); reason != "" {
			return reason
		}
	}
	for _, program := range programs {
		if !awkProgramOK(program) {
			return reasonFlag
		}
	}
	return ""
}

// awkProgramOK reports whether an awk program stays within reading its
// records and writing standard output: no command, no pipe, no file, no
// environment, no indirect call or include.
//
// The scanner tracks whether the previous token can end an expression, which
// is how awk itself tells a regular expression /a/ from a division a / b. A
// > or a | is a redirection only inside a print or printf statement;
// elsewhere it compares or joins.
func awkProgramOK(program string) bool {
	i, n := 0, len(program)
	operand := false // the previous token can end an expression, so a / divides
	inPrint := false // inside a print or printf statement
	for i < n {
		c := program[i]
		switch {
		case c == ' ', c == '\t':
			i++
		case c == '"':
			i++
			for i < n && program[i] != '"' {
				if program[i] == '\\' {
					i++
				}
				i++
			}
			if i >= n {
				return false
			}
			i++
			operand = true
		case c == '#':
			// A comment runs to the end of the line, and the command has none.
			return true
		case c == '/' && operand:
			operand = false
			i++
		case c == '/':
			i++
			for i < n && program[i] != '/' {
				if program[i] == '\\' {
					i++
				}
				i++
			}
			if i >= n {
				return false
			}
			i++
			operand = true
		case isIdent(c):
			j := i
			for j < n && isIdent(program[j]) {
				j++
			}
			word := program[i:j]
			if awkDeniedWords[word] {
				return false
			}
			switch {
			case word == "print", word == "printf":
				inPrint = true
				operand = false
			case awkKeywords[word]:
				operand = false
			case awkBuiltins[word], c >= '0' && c <= '9':
				operand = true
			case j < n && program[j] == '/':
				return false
			default:
				operand = false
			}
			i = j
		case c == ';', c == '}':
			inPrint = false
			operand = false
			i++
		case c == '>', c == '|':
			if inPrint {
				return false
			}
			operand = false
			i++
			if i < n && program[i] == c {
				i++
			}
		case c == '+', c == '-':
			// ++ and -- end an expression, whether they precede or follow it.
			if i+1 < n && program[i+1] == c {
				operand = true
				i += 2
			} else {
				operand = false
				i++
			}
		case c == '@':
			// @include, @load and the indirect call.
			return false
		case c == ')', c == ']', c == '.', c == '$':
			operand = true
			i++
		default:
			operand = false
			i++
		}
	}
	return true
}

// isIdent reports whether c may be part of an awk word.
func isIdent(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
