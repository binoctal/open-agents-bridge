package bridge

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
)

// A start installs the entry skill once the cloud says a config is saved,
// asking again while the cloud cannot be reached; without a saved config it
// writes nothing.
func TestSyncEntrySkillAtStart(t *testing.T) {
	tries, wait := entrySkillTries, entrySkillWait
	entrySkillTries, entrySkillWait = 5, time.Millisecond
	t.Cleanup(func() { entrySkillTries, entrySkillWait = tries, wait })

	for _, tc := range []struct {
		name    string
		answers []error
		want    string
	}{
		{"saved after the cloud comes", []error{
			&delegation.ConfigError{Kind: delegation.ErrUnreachable},
			&delegation.ConfigError{Kind: delegation.ErrUnreachable},
			nil,
		}, skill.EntryStateCurrent},
		{"never saved", []error{&delegation.ConfigError{Kind: delegation.ErrNotConfigured}}, skill.EntryStateMissing},
		{"cloud never reached", []error{&delegation.ConfigError{Kind: delegation.ErrUnreachable}}, skill.EntryStateMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claude, bridgeDir := t.TempDir(), t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", claude)
			calls := 0
			pull := func(context.Context, string, ...string) (*delegation.Config, error) {
				err := tc.answers[min(calls, len(tc.answers)-1)]
				calls++
				if err == nil {
					return &delegation.Config{}, nil
				}
				return nil, err
			}
			syncEntrySkillAtStart(bridgeDir, pull)
			if got := skill.EntryState(claude); got != tc.want {
				t.Fatalf("state %q, want %q (after %d pulls)", got, tc.want, calls)
			}
			if tc.want == skill.EntryStateMissing {
				if _, err := os.Stat(claude + "/skills"); !os.IsNotExist(err) {
					t.Fatalf("something was written: %v", err)
				}
			}
		})
	}
}
