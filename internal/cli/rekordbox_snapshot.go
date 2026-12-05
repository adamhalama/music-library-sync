package cli

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/changes"
	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
	"github.com/jaa/update-downloads/internal/rekordbox/pyruntime"
	"github.com/spf13/cobra"
)

type rekordboxSnapshotFlags struct {
	dbDir, pythonBin, pythonPath string
	allowRunningOnCopy           bool
}

func (f *rekordboxSnapshotFlags) bind(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringVar(&f.dbDir, "rekordbox-db-dir", "", "Rekordbox database directory containing master.db")
	flags.StringVar(&f.pythonBin, "python-bin", "", "Python executable with pyrekordbox available")
	flags.StringVar(&f.pythonPath, "python-path", "", "Extra PYTHONPATH for pyrekordbox")
	flags.BoolVar(&f.allowRunningOnCopy, "allow-running-on-copy", false, "Ignore writer processes for an independent library copy only (sidecars still refused)")
}

func newRekordboxSnapshotCommand(app *AppContext) *cobra.Command {
	var flags rekordboxSnapshotFlags
	var out string
	cmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Save a read-only inventory of a Rekordbox library",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			snapshot, path, err := captureRekordboxSnapshot(cmd, app, flags, &out, "")
			if err != nil {
				return err
			}
			if err := changes.Save(path, snapshot); err != nil {
				return withExitCode(exitcode.RuntimeFailure, fmt.Errorf("save Rekordbox snapshot %s: %w", path, err))
			}
			if app.Opts.JSON {
				return json.NewEncoder(app.IO.Out).Encode(map[string]string{"path": path})
			}
			_, err = fmt.Fprintln(app.IO.Out, path)
			return err
		},
	}
	flags.bind(cmd)
	cmd.Flags().StringVar(&out, "out", "", "Snapshot file path (defaults to UDL's state directory)")
	return cmd
}

func newRekordboxChangesCommand(app *AppContext) *cobra.Command {
	var flags rekordboxSnapshotFlags
	var since, to string
	cmd := &cobra.Command{
		Use:   "changes",
		Short: "Report changes since a Rekordbox snapshot and which counters caught them",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			before, err := loadRekordboxSnapshot(since)
			if err != nil {
				return withExitCode(exitcode.InvalidUsage, err)
			}
			var after bridge.LibrarySnapshot
			if cmd.Flags().Changed("to") {
				after, err = loadRekordboxSnapshot(to)
				if err != nil {
					return withExitCode(exitcode.InvalidUsage, err)
				}
			} else {
				after, _, err = captureRekordboxSnapshot(cmd, app, flags, nil, before.SchemaSHA256)
				if err != nil {
					return err
				}
			}
			report, err := changes.Compare(before, after)
			if err != nil {
				return withExitCode(exitcode.InvalidUsage, err)
			}
			if app.Opts.JSON {
				return json.NewEncoder(app.IO.Out).Encode(report)
			}
			printRekordboxChanges(app, report)
			return nil
		},
	}
	flags.bind(cmd)
	cmd.Flags().StringVar(&since, "since", "", "Base snapshot file")
	cmd.Flags().StringVar(&to, "to", "", "Later snapshot file (defaults to reading the library)")
	_ = cmd.MarkFlagRequired("since")
	for _, flag := range []string{"rekordbox-db-dir", "python-bin", "python-path", "allow-running-on-copy"} {
		cmd.MarkFlagsMutuallyExclusive("to", flag)
	}
	return cmd
}

func loadRekordboxSnapshot(raw string) (bridge.LibrarySnapshot, error) {
	path, err := config.ExpandPath(raw)
	if err != nil {
		return bridge.LibrarySnapshot{}, err
	}
	if path == "" {
		return bridge.LibrarySnapshot{}, fmt.Errorf("snapshot path must be set")
	}
	return changes.Load(path)
}

// A nil outputPath captures the library without persisting the snapshot.
func captureRekordboxSnapshot(cmd *cobra.Command, app *AppContext, flags rekordboxSnapshotFlags, outputPath *string, expectedSchema string) (bridge.LibrarySnapshot, string, error) {
	var empty bridge.LibrarySnapshot
	cfg, err := loadConfig(app)
	if err != nil {
		return empty, "", withExitCode(exitcode.InvalidConfig, err)
	}
	rbCfg, err := loadRekordboxSyncConfig(app, cfg)
	if err != nil {
		return empty, "", withExitCode(exitcode.InvalidConfig, err)
	}
	cfg = configWithRekordboxSyncDefaults(cfg, rbCfg)
	resolved, err := playlistsync.ResolveOptions(cfg, playlistsync.Options{RekordboxDBDir: flags.dbDir, OutPath: valueOrEmpty(outputPath)})
	if err != nil {
		return empty, "", withExitCode(exitcode.InvalidConfig, err)
	}
	var path string
	if outputPath != nil {
		path = resolved.OutPath
		if path == "" {
			name := time.Now().UTC().Format("20060102T150405.000000000Z") + ".json"
			path, err = config.ResolveStateFile(cfg.Defaults.StateDir, "rekordbox/snapshots/"+name)
			if err != nil {
				return empty, "", withExitCode(exitcode.InvalidConfig, err)
			}
		}
		path, err = playlistsync.SnapshotOutputPath(path, resolved.RekordboxDBDir)
		if err != nil {
			return empty, "", withExitCode(exitcode.InvalidUsage, err)
		}
	}
	ctx := cmd.Context()
	if err := playlistsync.CheckRekordboxSnapshotAllowed(ctx, resolved.RekordboxDBDir, flags.allowRunningOnCopy); err != nil {
		return empty, "", withExitCode(exitcode.InvalidUsage, err)
	}
	status := (pyruntime.Resolver{}).Status(ctx, pyruntime.Request{
		Config: cfg, PythonBin: flags.pythonBin, PythonPath: flags.pythonPath,
		ExplicitPython: flags.pythonBin != "" || flags.pythonPath != "",
	})
	if !status.Healthy {
		return empty, "", withExitCode(exitcode.MissingDependency, fmt.Errorf("%s; run udl rekordbox deps ensure or select --python-bin", status.Message))
	}
	snapshot, err := (bridge.Client{PythonBin: status.PythonBin, PythonPath: status.PythonPath}).Snapshot(ctx, resolved.RekordboxDBDir, expectedSchema)
	if err != nil {
		return empty, "", withExitCode(exitcode.RuntimeFailure, err)
	}
	if err := playlistsync.CheckRekordboxSnapshotAllowed(ctx, resolved.RekordboxDBDir, flags.allowRunningOnCopy); err != nil {
		return empty, "", withExitCode(exitcode.InvalidUsage, err)
	}
	return snapshot, path, nil
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func printRekordboxChanges(app *AppContext, report changes.Report) {
	fmt.Fprintf(app.IO.Out, "Local update count %d -> %d\n", report.SinceLocalUpdateCount, report.ToLocalUpdateCount)
	tables := make([]string, 0, len(report.Tables))
	for table := range report.Tables {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	count := 0
	for _, table := range tables {
		for _, row := range report.Tables[table] {
			counter := "counter did not catch"
			if row.CounterCaught {
				counter = "counter caught"
			}
			fmt.Fprintf(app.IO.Out, "%s %s %s (%s)\n", table, row.Kind, row.UUID, counter)
			count++
		}
	}
	for _, file := range report.Files {
		fmt.Fprintf(app.IO.Out, "%s %s (not counter-tracked)\n", file.Kind, file.Path)
	}
	fmt.Fprintf(app.IO.Out, "%d row changes, %d file changes\n", count, len(report.Files))
}
