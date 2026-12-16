package main

import "github.com/spf13/cobra"

// newDelegateDecisionCmd makes the `delegate decision` family of ADR 0018.
// The subcommands use the same delegateCommand machinery as lock-release;
// their names are translated to the internal decision-* commands in perform.
func newDelegateDecisionCmd() *cobra.Command {
	decision := &cobra.Command{
		Use:   "decision",
		Short: "Maintain locked decisions in source repositories",
		Long: `Maintains the locked-decisions registry docs/decisions/LOCKED.yaml
in a delegation's source checkout (ADR 0018). add and retire write the
registry but never commit it; list only reads.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	decision.AddCommand(
		delegateCommand("add --id <id> --decision \"<text>\" --paths <glob[,...]> --guards <glob[,...]>",
			"Add a locked decision to a delegation's source repository",
			`Adds one entry to docs/decisions/LOCKED.yaml in the source checkout
of a delegation. Without --repo this is the main repository; with --repo it is
the sibling repository or submodule whose Delegation.Repos[].Rel matches. The
command writes only the registry and does not commit it.`,
			"machine", "id", "repo", "decision", "paths", "guards", "pins", "mode", "review-by", "source"),
		delegateCommand("list [--id <id>] [--repo <rel>]",
			"List locked decisions and their use",
			`Lists the locked-decisions registry. Without --id it reads the
registry of the repository containing this directory; with --id it reads the
repositories of that delegation, optionally narrowed by --repo. For every
entry it shows the decision, mode, paths and guards, touch count, latest
touch, retirement state, stale and review warnings, and lock-release count
for warn entries.`,
			"machine", "id", "repo"),
		delegateCommand("retire --id <id> --decision <D1> --user-said \"<text>\"",
			"Retire one locked decision",
			`Sets retired: true on one entry of docs/decisions/LOCKED.yaml in the
source checkout of a delegation. --repo has the same meaning as in add. The
command writes only the registry and does not commit it. --user-said carries
the user's exact words and is shown by list.`,
			"machine", "id", "repo", "decision", "user-said"),
	)
	return decision
}
