package cli

import (
	"fmt"
	"os/signal"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/spf13/cobra"
)

func newMigrateCommand(app *AppContext) *cobra.Command {
	cmd := &cobra.Command{Use: "migrate", Short: "Migrate existing udl sources"}
	var sources []string
	var apply bool
	migrate := &cobra.Command{
		Use:   "spotdl-to-deemix",
		Short: "Seed deemix state from a spotDL source's existing audio files",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(sources) == 0 {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("select at least one source with --source"))
			}
			if apply && app.Opts.DryRun {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--apply cannot be combined with --dry-run"))
			}
			if app.Opts.JSON {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("this command does not support --json"))
			}
			path := strings.TrimSpace(app.Opts.ConfigPath)
			if path == "" {
				var err error
				path, err = config.UserConfigPath()
				if err != nil {
					return withExitCode(exitcode.InvalidConfig, err)
				}
			}
			path, err := config.ExpandPath(path)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), interruptSignals()...)
			defer stop()
			if err := engine.MigrateSpotDLToDeemix(ctx, path, sources, apply, app.IO.Out); err != nil {
				return withExitCode(exitcode.RuntimeFailure, err)
			}
			return nil
		},
	}
	migrate.Flags().StringArrayVar(&sources, "source", nil, "Spotify spotDL source ID (repeatable)")
	migrate.Flags().BoolVar(&apply, "apply", false, "Back up the config and legacy state, then apply the migration")
	cmd.AddCommand(migrate)
	return cmd
}

func warnDeprecatedSpotDL(app *AppContext, cfg config.Config) {
	for _, source := range cfg.Sources {
		if source.Adapter.Kind == "spotdl" {
			fmt.Fprintf(app.IO.ErrOut, "WARN: source %q uses deprecated spotdl. Plan the migration with udl migrate spotdl-to-deemix --source %q\n", source.ID, source.ID)
		}
	}
}
