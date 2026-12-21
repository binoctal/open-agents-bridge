package main

import "github.com/spf13/cobra"

// newDelegateConfigCmd makes the `delegate config` family of ADR 0019: the
// local configuration file of a repository. The subcommands use the same
// delegateCommand machinery as the others; their names become the
// ConfigAction of the call in perform.
func newDelegateConfigCmd() *cobra.Command {
	config := &cobra.Command{
		Use:   "config",
		Short: "Export or show the delegation configuration of this repository",
		Long: `The local configuration file .open-agents/delegation.json at the
root of the source repository takes the cloud's delegation card over field
by field (ADR 0019): every round and every delegation command reads it
again, and a file that cannot be read or validated refuses the round — the
reason names the file and the field, never a value of it. Without the file
everything is exactly as before.

config init exports the effective configuration (the cloud card, when the
repository has no file yet) into the file, every field written. profile
identities are written by name only: never a profile id, never any of a
profile's content or variables. When the file already exists the export is
refused with exit code 2 and the file is left exactly as it is — rename or
move it away yourself before exporting again; there is no --force.

config show prints the effective configuration: its source, the file's
path when one is in effect, and for every role the engine, the identity,
the model and the time limit — with which fields come from the file and
which from the cloud card. The human text comes first; the last line of
the output is the JSON result, as for every delegate command.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	config.AddCommand(
		delegateCommand("init [--repo <path>]",
			"Export the effective delegation configuration into the local file",
			`Writes .open-agents/delegation.json at the root of the repository
(--repo, or the repository of this directory) with the effective delegation
configuration as it is now, version 1, every field written. Refused with
exit code 2 when the file already exists: it is not read, not changed and
not removed — rename or move it away yourself first.`,
			"machine", "repo"),
		delegateCommand("show [--repo <path>]",
			"Show the effective delegation configuration and where it comes from",
			`Prints the effective delegation configuration of the repository
(--repo, or the repository of this directory): the source (local file,
project card or account card), the file's path when one is in effect, each
role's engine, identity, model and time limit, and which fields the local
file takes over. Without a local file this is exactly the cloud card.`,
			"machine", "repo"),
	)
	return config
}
