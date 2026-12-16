package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/jaa/update-downloads/internal/navidrome"
	"github.com/spf13/cobra"
)

func newNavidromeCommand(app *AppContext) *cobra.Command {
	var dir, target string
	root := &cobra.Command{Use: "navidrome", Short: "Back up Navidrome stars, plays and playlists"}
	root.PersistentFlags().StringVar(&dir, "out", "", "Dedicated private backup directory (required)")
	export := &cobra.Command{Use: "export-db", Short: "Fetch a verified snapshot over SSH and retain eight copies", Args: cobra.NoArgs}
	export.Flags().StringVar(&target, "ssh-target", "", "Restricted SSH host alias (required)")
	status := &cobra.Command{Use: "status", Short: "Check the latest local backup and last attempt offline", Args: cobra.NoArgs}
	run := func(cmd *cobra.Command, args []string) error {
		if dir == "" || (cmd == export && target == "") {
			return withExitCode(exitcode.InvalidUsage, errors.New("specify --out and, for export-db, --ssh-target"))
		}
		if app.Opts.DryRun {
			return withExitCode(exitcode.InvalidUsage, errors.New("use navidrome status for an offline check"))
		}
		var at time.Time
		var err error
		if cmd == export {
			at, err = navidrome.Export(cmd.Context(), target, dir)
		} else {
			at, err = navidrome.Status(cmd.Context(), dir)
		}
		when := ""
		if !at.IsZero() {
			when = at.Format(time.RFC3339)
		}
		if app.Opts.JSON {
			if e := json.NewEncoder(app.IO.Out).Encode(map[string]any{"ok": err == nil, "created_at": when}); e != nil {
				return e
			}
		} else if when != "" {
			fmt.Fprintln(app.IO.Out, "Navidrome backup:", when)
		}
		return err
	}
	export.RunE, status.RunE = run, run
	root.AddCommand(export, status)
	return root
}
