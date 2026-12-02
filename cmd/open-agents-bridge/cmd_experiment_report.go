package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/api"
	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/serverproof"
	"github.com/spf13/cobra"
)

// `open-agents-bridge experiment-report --file <json>`: uploads the results of
// one delegation experiment (delegation vs. a single-model baseline on the
// same tasks) with the machine token, so the web can compare the two arms.
// It talks to the cloud directly; no bridge needs to be running.

var experimentIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

var experimentReportCmd = newExperimentReportCmd()

func newExperimentReportCmd() *cobra.Command {
	var machine, file string
	cmd := &cobra.Command{
		Use:   "experiment-report --file <json>",
		Short: "Upload the results of a delegation experiment",
		Long: `Uploads the results of one delegation experiment, as the
experiment script wrote them: {"experimentId", "label", "results": [...]}.
Sending the same results again replaces them; nothing else is changed.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: false,
		RunE: func(cmd *cobra.Command, args []string) error {
			if file == "" {
				return errors.New("--file is required")
			}
			report, err := readExperimentReport(file)
			if err != nil {
				return err
			}
			name := machineNamedBy(machine)
			if name == "" {
				names, _ := config.ListMachines()
				if len(names) != 1 {
					return fmt.Errorf("machine name is required: pass -d <machine> (paired: %s)", strings.Join(names, ", "))
				}
				name = names[0]
			}
			cfg, err := config.LoadMachine(name)
			if err != nil {
				return fmt.Errorf("machine '%s' is not paired", name)
			}
			if err := serverproof.Ensure(cfg.ServerURL, nil); err != nil {
				return fmt.Errorf("the server's identity is not proved: %w", err)
			}
			body, status, err := api.NewClient(cfg).PostWithStatusTimeout(
				delegation.ExperimentsPath, report, delegation.StatsPostTimeout)
			if status == 0 {
				return fmt.Errorf("the cloud is unreachable: %v", err)
			}
			if status < 200 || status >= 300 {
				return fmt.Errorf("the cloud answered HTTP %d: %s", status, strings.TrimSpace(string(body)))
			}
			fmt.Fprintf(cmd.OutOrStdout(), "uploaded %d results of experiment %s\n", len(report.Results), report.ExperimentID)
			return nil
		},
	}
	cmd.Flags().StringVarP(&machine, "machine", "d", "", "Machine whose token uploads (default: OPEN_AGENTS_MACHINE, or the only paired one)")
	cmd.Flags().StringVar(&file, "file", "", "JSON file with the experiment results")
	return cmd
}

func readExperimentReport(path string) (*delegation.ExperimentReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var report delegation.ExperimentReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("%s is not an experiment report: %w", path, err)
	}
	switch {
	case !experimentIDPattern.MatchString(report.ExperimentID):
		return nil, errors.New("experimentId must be 1-64 of A-Z a-z 0-9 . _ -")
	case len(report.Results) == 0:
		return nil, errors.New("the report has no results")
	case len(report.Results) > delegation.MaxExperimentResults:
		return nil, fmt.Errorf("at most %d results per report", delegation.MaxExperimentResults)
	}
	return &report, nil
}
