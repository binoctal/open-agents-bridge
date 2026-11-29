// Package skill holds the delegation skill the bridge installs into every
// delegation workspace. It is the text that tells a main session how to run
// implementation, review and acceptance rounds; the bridge itself does not
// orchestrate them.
package skill

import (
	"embed"
	"fmt"
	"io/fs"
	"strings"
)

// DirName is the skill's directory name, and the name in its frontmatter.
const DirName = "delegate-task"

// FS holds the skill directory as embedded at build time: delegate-task/…
//
//go:embed delegate-task
var FS embed.FS

// Files returns the skill's files as path → content. A path is relative to
// the skill directory and uses slashes: "SKILL.md" is the skill itself.
func Files() (map[string]string, error) {
	out := map[string]string{}
	err := fs.WalkDir(FS, DirName, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			return nil
		}
		content, err := FS.ReadFile(p)
		if err != nil {
			return err
		}
		// Embed paths always use slashes.
		rel := strings.TrimPrefix(p, DirName+"/")
		if rel == p {
			return fmt.Errorf("delegation skill: %s is not inside %s", p, DirName)
		}
		out[rel] = string(content)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("delegation skill: %w", err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("delegation skill: %s is empty", DirName)
	}
	return out, nil
}
