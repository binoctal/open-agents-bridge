package delegation

import "strings"

// An environment failure is a verify command that failed because the machine
// gave out — a path too long for the file system, no space left, too many open
// files, no memory, a process killed for it — not because the code is wrong.
// dl-ey3kkv (2026-12-05) burned its gate on a vitest worker whose directory
// crossed the file system's name limit, and the delegation was held for
// rework its work had never caused. Such a round now counts toward neither
// side of the rework gate, and every report says what was hit.

// envFailSignatures are what a failing tool prints when the environment, not
// the code, is what broke.
var envFailSignatures = []string{
	"File name too long",
	"ENAMETOOLONG",
	"ERR_RUNTIME_FAILURE",
	"ENOSPC",
	"EMFILE",
	"Cannot allocate memory",
}

// envFailNote is what an exit code alone says about the environment.
const envFailNote = "退出码 137：进程被杀，常见于内存不足（OOM）"

// environmentFailureOf says why a failed verify command looks like the
// environment's doing: the line of output that carries a signature, or the
// note of an exit code that says the machine gave out. "" when the failure
// carries no such sign. exitCode is only read for the codes no output
// explains better.
func environmentFailureOf(exitCode int, output string) string {
	if exitCode == 0 {
		return ""
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		for _, sig := range envFailSignatures {
			if strings.Contains(line, sig) {
				return Cut(oneLine(line), 200)
			}
		}
	}
	if exitCode == 137 {
		return envFailNote
	}
	return ""
}
