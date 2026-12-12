package cli

import (
	"fmt"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/spf13/cobra"
)

func newConfigCommand(app *AppContext) *cobra.Command {
	cmd := &cobra.Command{Use: "config", Short: "Manage the download config"}
	var apply, titleID bool
	migrate := &cobra.Command{
		Use: "migrate", Short: "Preview the move from version 1 to 2", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(app.Opts.ConfigPath) == "" || app.Opts.JSON || apply && (app.Opts.NoInput || app.Opts.DryRun) {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("config migrate requires --config, text output and interactive confirmation for --apply"))
			}
			path, err := config.ExpandPath(app.Opts.ConfigPath)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			var confirm func() (bool, error)
			if apply {
				confirm = func() (bool, error) { return promptYesNo(app, "Back up and replace this config?") }
			}
			if err := config.MigrateV2(path, titleID, app.IO.Out, confirm); err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			if !apply {
				fmt.Fprintln(app.IO.Out, "Preview only. Repeat with --apply to confirm and save.")
			}
			return nil
		},
	}
	migrate.Flags().BoolVar(&apply, "apply", false, "Confirm, back up and replace the selected YAML file")
	migrate.Flags().BoolVar(&titleID, "title-id", false, "Use title [ID] for new ordinary SoundCloud downloads")
	cmd.AddCommand(migrate)
	return cmd
}
