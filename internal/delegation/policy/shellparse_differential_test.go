package policy

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// The stubs separate the words they record with \001 and end a record with
// \002. The policy refuses a control character wherever it appears, so no
// recorded word can hold either.
const (
	stubWordSeparator = "\x01"
	stubRecordEnd     = "\x02"
)

// stubPrelude returns the prologue of the script: it turns every executable of
// the allow-list into a shell function that records the arguments it was
// given, on descriptor 9. The command under test follows it, so the shell
// reads the command as the source of the script, the way it reads the argument
// of -c. Nothing a command names is run for real.
func stubPrelude() string {
	var b strings.Builder
	b.WriteString("SOH=$(command printf '\\001')\nSTX=$(command printf '\\002')\nexec 9>>\"$OA_WORDS\"\n")
	names := make([]string, 0, len(toolRules))
	for name := range toolRules {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&b, "%s() { r=%q; for a in \"$@\"; do r=\"$r$SOH$a\"; done; command printf '%%s%%s' \"$r\" \"$STX\" >&9; }\n", name, name)
	}
	return b.String()
}

// TestShellSeesWhatThePolicyJudged runs every command the table allows through
// the real shells, with the stubs in place of the executables, and compares
// what the shell made of the line with what the policy judged: the words of
// each simple command, and the files the output redirects created. The policy
// judges the words of its own lexer; a line the shell splits up differently
// would run words no rule saw.
//
// PATH names no directory, so a word that is not a stub runs nothing.
func TestShellSeesWhatThePolicyJudged(t *testing.T) {
	f := newFixture(t)
	prelude := stubPrelude()
	compared := 0
	for _, shell := range []string{"sh", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			t.Logf("%s is not installed here: its half of the comparison is skipped", shell)
			continue
		}
		dir := t.TempDir()
		for _, family := range commandFamilies(f.ws, f.home, f.outside) {
			for i, c := range family.cases {
				if !c.allow || (c.symlink && !f.links) {
					continue
				}
				simples, reason := parseCommand(c.command)
				if reason != "" {
					t.Fatalf("%s[%d] %q is allowed by the table and refused by the lexer: %s", family.name, i, c.command, reason)
				}
				toks, _ := lex(c.command)
				judged, outputs := theShellRuns(toks)
				if len(judged) != len(simples) && !skipsAfterOr(toks) {
					t.Fatalf("%s[%d] %q: the lexer groups %d commands where parseCommand finds %d", family.name, i, c.command, len(judged), len(simples))
				}
				if namesAPath(simples) {
					// A path runs a file; no stub stands in its way.
					continue
				}
				compared++
				record := filepath.Join(dir, fmt.Sprintf("%d.words", compared))
				before := filesBelow(t, f.ws)
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				cmd := exec.CommandContext(ctx, path, "-c", prelude+c.command)
				cmd.Dir = f.ws
				cmd.Env = []string{"PATH=/nonexistent", "HOME=" + f.home, "LC_ALL=C", "OA_WORDS=" + record}
				runErr := cmd.Run()
				cancel()

				sort.Strings(judged)
				seen := recorded(t, record)
				if len(judged) != len(seen) || !sameList(judged, seen) {
					t.Errorf("%s: the shell %s and the policy read %q differently\n    policy judged %q\n    %s ran      %q (error: %v)",
						family.name, shell, c.command, judged, shell, seen, runErr)
					continue
				}

				// The files the line created are the targets of its > and >>
				// redirects, and nothing else.
				var want []string
				for _, target := range outputs {
					if target == "/dev/null" {
						continue
					}
					rel := relativeTo(f.ws, target)
					if !before[rel] {
						want = append(want, rel)
					}
				}
				after := filesBelow(t, f.ws)
				var created []string
				for name := range after {
					if !before[name] {
						created = append(created, name)
					}
				}
				sort.Strings(want)
				sort.Strings(created)
				if !sameList(want, created) {
					t.Errorf("%s: the shell %s created %q where the policy judged the targets %q of %q",
						family.name, shell, created, want, c.command)
				}
			}
		}
	}
	if compared == 0 {
		t.Skip("neither sh nor bash is installed here")
	}
	t.Logf("%d allowed commands compared with the shells, each word by word", compared)
}

// theShellRuns lists what the shells run when every command succeeds, from the
// tokens of the line: the words of each simple command that runs, and the
// targets of the output redirects of those commands. A stub always succeeds,
// so nothing after a || runs: the side before it already did.
func theShellRuns(toks []token) (records, outputs []string) {
	var words, targets []string
	skipped := false
	closeCommand := func() {
		if len(words) > 0 && !skipped {
			records = append(records, strings.Join(words, stubWordSeparator))
			outputs = append(outputs, targets...)
		}
		words, targets, skipped = nil, nil, false
	}
	for _, tok := range toks {
		switch tok.kind {
		case tokWord:
			words = append(words, tok.text)
		case tokRedirect:
			if tok.op == ">" || tok.op == ">>" {
				targets = append(targets, tok.text)
			}
		case tokOp:
			closeCommand()
			// What follows a || stays unsaid until the ; ends the list.
			if tok.text == ";" {
				skipped = false
			} else if tok.text == "||" {
				skipped = true
			}
		}
	}
	closeCommand()
	return records, outputs
}

// skipsAfterOr reports whether the line holds a ||: commands after it do not
// run, so the count of the commands run is below the count of the commands
// judged.
func skipsAfterOr(toks []token) bool {
	for _, tok := range toks {
		if tok.kind == tokOp && tok.text == "||" {
			return true
		}
	}
	return false
}

// namesAPath reports whether a simple command of the line runs a file written
// with a path.
func namesAPath(simples []simple) bool {
	for _, s := range simples {
		if len(s.words) > 0 && strings.Contains(s.words[0], "/") {
			return true
		}
	}
	return false
}

// recorded reads the records the stubs wrote: one per simple command run, the
// words separated by \001.
func recorded(t *testing.T, file string) []string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var records []string
	for _, r := range strings.Split(string(data), stubRecordEnd) {
		if r != "" {
			records = append(records, r)
		}
	}
	sort.Strings(records)
	return records
}

// filesBelow lists the files and the links below dir, by their path relative
// to it.
func filesBelow(t *testing.T, dir string) map[string]bool {
	t.Helper()
	found := map[string]bool{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			found[relativeTo(dir, p)] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// relativeTo writes an absolute path below dir relative to dir. A path that is
// not absolute is returned as it is.
func relativeTo(dir, p string) string {
	if !strings.HasPrefix(p, "/") {
		return p
	}
	return strings.TrimPrefix(strings.TrimPrefix(p, dir), "/")
}

// sameList reports whether two sorted lists hold the same strings.
func sameList(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
