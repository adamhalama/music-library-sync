package cli

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/spf13/cobra"
)

func newAuditCommand(app *AppContext) *cobra.Command {
	cmd := &cobra.Command{Use: "audit", Short: "Check saved downloads against local files"}
	var id string
	spotify := &cobra.Command{
		Use:   "spotify",
		Short: "Report Spotify state discrepancies offline, including disabled sources",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(app)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			if err := config.Validate(cfg); err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			found := false
			var failures []error
			for _, source := range cfg.Sources {
				if source.Type != config.SourceTypeSpotify || id != "" && source.ID != id {
					continue
				}
				found = true
				if err := auditSpotifySource(app, cfg.Defaults, source); err != nil {
					failures = append(failures, fmt.Errorf("[%s] %w", source.ID, err))
				}
			}
			if !found {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("no matching Spotify source"))
			}
			return errors.Join(failures...)
		},
	}
	spotify.Flags().StringVar(&id, "source", "", "Check only this Spotify source ID")
	cmd.AddCommand(spotify)
	return cmd
}

func auditSpotifySource(app *AppContext, defaults config.Defaults, source config.Source) error {
	var err error
	source.StateFile, err = config.ResolveStateFile(defaults.StateDir, source.StateFile)
	if err != nil {
		return err
	}
	source.TargetDir, err = config.ResolveTargetDir(source.TargetDir)
	if err != nil {
		return err
	}
	rows, err := engine.AuditSpotifyState(source)
	if err != nil {
		return err
	}

	counts := map[string]int{}
	encoder := json.NewEncoder(app.IO.Out)
	for _, row := range rows {
		counts[row.Status]++
		if app.Opts.Quiet || row.Status == "present" && !app.Opts.Verbose {
			continue
		}
		if app.Opts.JSON {
			err = encoder.Encode(struct {
				SourceID string `json:"source_id"`
				engine.SpotifyAuditEntry
			}{source.ID, row})
		} else {
			_, err = fmt.Fprintf(app.IO.Out, "[%s] %s %s %q (%s)\n", source.ID, row.Status, row.TrackID, row.DisplayName, row.Reason)
		}
		if err != nil {
			return err
		}
	}
	if app.Opts.JSON {
		return encoder.Encode(map[string]any{"source_id": source.ID, "total": len(rows), "counts": counts})
	}
	_, err = fmt.Fprintf(app.IO.Out, "[%s] %d records, %d present, %d missing, %d moved, %d ambiguous, %d unknown\n",
		source.ID, len(rows), counts["present"], counts["missing"], counts["moved"], counts["ambiguous"], counts["unknown"])
	return err
}
