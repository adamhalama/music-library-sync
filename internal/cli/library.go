package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/adapters/deemix"
	"github.com/jaa/update-downloads/internal/adapters/scdl"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/jaa/update-downloads/internal/librarysync"
	"github.com/jaa/update-downloads/internal/output"
	"github.com/jaa/update-downloads/internal/songchange"
	"github.com/spf13/cobra"
)

func newLibraryCommand(app *AppContext) *cobra.Command {
	group := &cobra.Command{Use: "library", Short: "Compare and maintain music files on two machines"}
	appendOnly := &cobra.Command{Use: "append-only", Short: "Copy files for append-only sources"}
	appendOnly.AddCommand(newLibraryAppendSyncCommand(app), newLibraryRecordCommand(app, "ids"), newLibraryRecordCommand(app, "check-record"), newLibraryRecordCommand(app, "record"), newLibraryReceiveCommand(app))
	group.AddCommand(newPhoneHandoffCommand(app), newPhoneLocalCommand(app, false), newPhoneLocalCommand(app, true), newLibraryStatusCommand(app), newLibraryDeleteCommand(app), newLibraryQuarantineCommand(app), appendOnly, newLibraryScanCommand(app), newLibraryPublicationCommand(app, "discover"), newLibraryPublicationCommand(app, "publish"), newLibraryPublicationCommand(app, "retry-playback"))
	return group
}

func libraryArgs(check cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		return withExitCode(exitcode.InvalidUsage, check(cmd, args))
	}
}

func libraryConfig(app *AppContext) (*librarysync.Library, error) {
	cfg, err := loadConfig(app)
	if err != nil {
		return nil, withExitCode(exitcode.InvalidConfig, err)
	}
	library, err := librarysync.New(cfg)
	return library, withExitCode(exitcode.InvalidConfig, err)
}

func emitLibrary(app *AppContext, name output.EventName, human string, details map[string]any) error {
	if app.Opts.JSON {
		return output.NewJSONEmitter(app.IO.Out).Emit(output.Event{
			Timestamp: time.Now(), Level: output.LevelInfo, Event: name, Message: human, Details: details,
		})
	}
	_, err := fmt.Fprintln(app.IO.Out, human)
	return err
}

func libraryRunError(err error) error {
	if errors.Is(err, context.Canceled) {
		return withExitCode(exitcode.Interrupted, err)
	}
	return err
}

func newLibraryStatusCommand(app *AppContext) *cobra.Command {
	var deep bool
	cmd := &cobra.Command{
		Use: "status", Short: "Report differences between the local and peer music libraries",
		Args: libraryArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			library, err := libraryConfig(app)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), interruptSignals()...)
			defer stop()
			status, err := library.StatusWithOptions(ctx, librarysync.StatusOptions{Deep: deep})
			if err != nil {
				return libraryRunError(err)
			}
			if err := emitLibrary(app, "library_status", libraryStatusText(status), map[string]any{"status": status}); err != nil {
				return err
			}
			if status.Changed() {
				return withExitCode(exitcode.PartialSuccess, fmt.Errorf("library differences found"))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&deep, "deep", false, "Hash every visible file on both sides and fail on unmapped files, archive-only IDs, or missing mappings")
	return cmd
}

func libraryStatusText(status librarysync.Status) string {
	var lines []string
	for _, group := range []struct {
		label string
		paths []string
	}{
		{"Only on this machine", status.LocalOnly},
		{"Only on the peer", status.PeerOnly},
		{"Syncthing conflicts on this machine", status.LocalConflicts},
		{"Syncthing conflicts on the peer", status.PeerConflicts},
		{"Append-only files only on this machine", status.AppendLocalOnly},
		{"Append-only files only on the peer", status.AppendPeerOnly},
	} {
		if len(group.paths) == 0 {
			continue
		}
		lines = append(lines, group.label)
		for _, path := range group.paths {
			lines = append(lines, fmt.Sprintf("  %q", path))
		}
	}
	for _, different := range status.SizeDifferences {
		lines = append(lines, fmt.Sprintf("Different size for %q (local %d, peer %d bytes)", different.Path, different.LocalSize, different.PeerSize))
	}
	for _, diff := range status.ContentDifferences {
		lines = append(lines, fmt.Sprintf("Different content (same size %d bytes) for %q (local %s, peer %s)", diff.Size, diff.Path, diff.LocalSHA256, diff.PeerSHA256))
	}
	for _, unreadable := range status.UnreadableFiles {
		lines = append(lines, fmt.Sprintf("Unreadable %s file %q: %s", unreadable.Side, unreadable.Path, unreadable.Error))
	}
	for _, variants := range status.Variants {
		lines = append(lines, fmt.Sprintf("Case or Unicode variants (local %q, peer %q)", variants.Local, variants.Peer))
	}
	for _, missing := range status.MissingRecorded {
		lines = append(lines, fmt.Sprintf("Recorded track missing on %s (source %q, ID %s): %q", missing.Side, missing.SourceID, missing.ProviderID, missing.Path))
	}
	for _, issue := range status.RecordIssues {
		msg := fmt.Sprintf("Record issue (%s, %s, source %q)", issue.Kind, issue.Side, issue.SourceID)
		if issue.Path != "" {
			msg += fmt.Sprintf(" %q", issue.Path)
		}
		if issue.ProviderID != "" {
			msg += fmt.Sprintf(" ID %s", issue.ProviderID)
		}
		if issue.Detail != "" {
			msg += ": " + issue.Detail
		}
		lines = append(lines, msg)
	}
	if !status.Changed() {
		lines = append(lines, "No library differences")
	}
	if len(status.UnmappedFiles) > 0 {
		lines = append(lines, "Files with no record")
		for _, path := range status.UnmappedFiles {
			lines = append(lines, fmt.Sprintf("  %q", path))
		}
	}
	if len(status.ArchiveOnly) > 0 {
		lines = append(lines, "Archive-only IDs")
		for _, entry := range status.ArchiveOnly {
			lines = append(lines, fmt.Sprintf("  %s (%s, source %q)", entry.ProviderID, entry.Side, entry.SourceID))
		}
	}
	if len(status.MissingMappings) > 0 {
		lines = append(lines, "Mappings missing on one side")
		for _, entry := range status.MissingMappings {
			lines = append(lines, fmt.Sprintf("  %q (ID %s missing on %s, source %q)", entry.Path, entry.ProviderID, entry.MissingOn, entry.SourceID))
		}
	}
	if len(status.AppendFolders) > 0 {
		lines = append(lines, fmt.Sprintf("Append-only folders: %q", status.AppendFolders))
	}
	return strings.Join(lines, "\n")
}

func newLibraryDeleteCommand(app *AppContext) *cobra.Command {
	return &cobra.Command{
		Use: "delete <path>...", Short: "Confirm and move music files to quarantine on both machines",
		Args: libraryArgs(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, paths []string) error {
			library, err := libraryConfig(app)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), interruptSignals()...)
			defer stop()
			return runLibraryDelete(ctx, app, library, paths, cliSongConfirmer(app))
		},
	}
}

func runLibraryDelete(ctx context.Context, app *AppContext, library *librarysync.Library, paths []string, ask songchange.Confirmer) error {
	plan, err := library.PlanDelete(ctx, paths)
	if err != nil {
		var invalid *librarysync.InvalidPathError
		if errors.As(err, &invalid) {
			return withExitCode(exitcode.InvalidUsage, err)
		}
		return libraryRunError(err)
	}
	var lines []string
	var pending []songchange.Item
	for _, item := range plan {
		lines = append(lines, fmt.Sprintf("%q\n  This machine %q (%s)\n  Peer %q (%s)",
			item.Path, item.LocalPath, libraryPresence(item.Local != nil), item.PeerPath, libraryPresence(item.Peer != nil)))
		if item.Local != nil || item.Peer != nil {
			pending = append(pending, songchange.Item{Path: item.Path, Kind: songchange.Remove, Reason: "moved to quarantine on both machines by udl library delete wherever present"})
		}
	}
	if err := emitLibrary(app, "library_delete_plan", strings.Join(lines, "\n"), map[string]any{"files": plan, "dry_run": app.Opts.DryRun}); err != nil {
		return err
	}
	if app.Opts.DryRun || len(pending) == 0 {
		return nil
	}
	decision, err := songchange.Confirm("library delete", pending, ask)
	if err != nil {
		return libraryRunError(err)
	}
	if len(decision.Approved) == 0 {
		return withExitCode(exitcode.PartialSuccess, fmt.Errorf("deletion was not confirmed"))
	}
	results, applyErr := library.ApplyDelete(ctx, plan)
	lines = nil
	for _, item := range results {
		line := fmt.Sprintf("%q (local %s, peer %s)", item.Path,
			libraryQuarantineOutcome(item.LocalStatus, item.LocalQuarantine),
			libraryQuarantineOutcome(item.PeerStatus, item.PeerQuarantine))
		if item.Error != "" {
			line += " — " + item.Error
		}
		lines = append(lines, line)
	}
	if len(results) != 0 {
		if err := emitLibrary(app, "library_delete_result", strings.Join(lines, "\n"), map[string]any{"files": results}); err != nil {
			return errors.Join(applyErr, err)
		}
	}
	return libraryRunError(applyErr)
}

func libraryPresence(present bool) string {
	if present {
		return "present"
	}
	return "absent"
}

func libraryQuarantineOutcome(status, location string) string {
	switch status {
	case "quarantined":
		return fmt.Sprintf("moved to quarantine at %q", location)
	case "failed":
		if location != "" {
			return fmt.Sprintf("failed (quarantine copy at %q)", location)
		}
		return "failed"
	default:
		return status
	}
}

func newLibraryQuarantineCommand(app *AppContext) *cobra.Command {
	var expectedRoot string
	cmd := &cobra.Command{
		Use: "quarantine", Hidden: true, Short: "SSH plumbing to quarantine planned files locally",
		Args: libraryArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if app.Opts.DryRun {
				return withExitCode(exitcode.InvalidUsage, errors.New("library quarantine does not support --dry-run"))
			}
			cfg, err := loadConfig(app)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			var entries []librarysync.QuarantineEntry
			decoder := json.NewDecoder(app.IO.In)
			decoder.DisallowUnknownFields()
			if decoder.Decode(&entries) != nil || entries == nil || decoder.Decode(new(any)) != io.EOF {
				return withExitCode(exitcode.InvalidUsage, errors.New("invalid quarantine manifest"))
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), interruptSignals()...)
			defer stop()
			results, err := librarysync.Quarantine(ctx, cfg, expectedRoot, entries)
			if err != nil {
				return libraryRunError(err)
			}
			if err := json.NewEncoder(app.IO.Out).Encode(results); err != nil {
				return err
			}
			for _, r := range results {
				if r.Error != "" || (r.Status != "quarantined" && r.Status != "absent") {
					return withExitCode(exitcode.PartialSuccess, errors.New("library quarantine incomplete"))
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&expectedRoot, "expect-root", "", "Check the peer library root before moving files to quarantine")
	return cmd
}

func newLibraryAppendSyncCommand(app *AppContext) *cobra.Command {
	var sourceID string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use: "sync", Short: "Copy missing append-only files in both directions",
		Args: libraryArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if timeout <= 0 {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--timeout must be positive"))
			}
			library, err := libraryConfig(app)
			if err != nil {
				return err
			}
			if sourceID != "" && !library.HasAppendSource(sourceID) {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("source %q has no append-only folder in the library", sourceID))
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), interruptSignals()...)
			defer stop()
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			report, transferErr := library.SyncAppendOnly(ctx, sourceID, app.Opts.DryRun)
			var lines []string
			for _, item := range report.Items {
				var line string
				if item.Direction != "" {
					line = fmt.Sprintf("%s %q (%s, source %q)", strings.ReplaceAll(item.Outcome, "_", " "), item.Path, strings.ReplaceAll(item.Direction, "_", " "), item.SourceID)
				} else {
					line = fmt.Sprintf("%s %q (source %q)", strings.ReplaceAll(item.Outcome, "_", " "), item.Path, item.SourceID)
				}
				if item.OtherPath != "" {
					line += fmt.Sprintf(" at %q", item.OtherPath)
				}
				switch {
				case item.IDNotRecorded != "":
					line += fmt.Sprintf(" (%s) id_not_recorded: %s", item.Receiver, item.IDNotRecorded)
				case item.RecordedID != "":
					line += fmt.Sprintf(" (%s) recorded_id: %s", item.Receiver, item.RecordedID)
				case item.WouldRecordID != "":
					line += fmt.Sprintf(" (%s) would_record_id: %s", item.Receiver, item.WouldRecordID)
				}
				if item.Error != "" {
					line += " — " + item.Error
				}
				lines = append(lines, line)
			}
			lines = append(lines, fmt.Sprintf("Copied %d, would copy %d, already present %d, unmapped %d, renamed elsewhere %d, collisions %d, record conflicts %d, failed %d",
				report.Copied, report.WouldCopy, report.AlreadyPresent, report.Unmapped, report.Renamed, report.Collisions, report.RecordConflicts, report.Failed))
			err = emitLibrary(app, "library_append_only_sync", strings.Join(lines, "\n"), map[string]any{"report": report, "dry_run": app.Opts.DryRun})
			if err != nil || transferErr != nil {
				return libraryRunError(errors.Join(transferErr, err))
			}
			if report.Failed > 0 {
				return withExitCode(exitcode.PartialSuccess, fmt.Errorf("%d append-only file operations failed", report.Failed))
			}
			if report.RecordConflicts > 0 {
				return withExitCode(exitcode.PartialSuccess, fmt.Errorf("%d append-only record conflicts found", report.RecordConflicts))
			}
			if report.Unrecorded > 0 {
				return withExitCode(exitcode.PartialSuccess, fmt.Errorf("%d append-only IDs not recorded", report.Unrecorded))
			}
			if report.Renamed+report.Collisions > 0 {
				return withExitCode(exitcode.PartialSuccess, fmt.Errorf("append-only renames or collisions found"))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&sourceID, "source", "", "Copy files for this append-only source only")
	cmd.Flags().DurationVar(&timeout, "timeout", librarysync.DefaultAppendTimeout, "Total time allowed for the append-only sync run")
	return cmd
}

func newLibraryScanCommand(app *AppContext) *cobra.Command {
	options := librarysync.ScanOptions{
		OnWait: func(message string) { fmt.Fprintln(app.IO.ErrOut, message) },
	}
	cmd := &cobra.Command{
		Use: "scan", Short: "Run a locked Navidrome scan and wait for completion",
		Args: libraryArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if options.Timeout <= 0 {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--timeout must be positive"))
			}
			cfg, err := loadConfig(app)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			scanner, err := librarysync.NewScanner(cfg, options)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			if app.Opts.DryRun {
				return emitLibrary(app, "library_scan", "Would run a locked Navidrome scan", map[string]any{"dry_run": true})
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), interruptSignals()...)
			defer stop()
			result, err := scanner.Run(ctx, options)
			if err != nil {
				return libraryRunError(err)
			}
			message := "Navidrome scan complete"
			if result.Skipped {
				message = "Navidrome scan skipped because the Syncthing sequence and append-only files are unchanged"
			}
			if result.Warning != "" && !app.Opts.JSON {
				fmt.Fprintln(app.IO.ErrOut, "WARN:", result.Warning)
			}
			return emitLibrary(app, "library_scan", message, map[string]any{"result": result})
		},
	}
	cmd.Flags().BoolVar(&options.WaitSettled, "wait-settled", false, "Wait for the Syncthing folder and local staging to settle")
	cmd.Flags().BoolVar(&options.IfChanged, "if-changed", false, "Skip if the Syncthing sequence and append-only files match the last successful scan")
	cmd.Flags().DurationVar(&options.Timeout, "timeout", librarysync.DefaultScanTimeout, "Total time allowed for lock, settle wait, and scan")
	return cmd
}

// SSH plumbing uses plain JSON and only the local machine's config. No
// command needs a peer section or opens a connection back to the caller.
func newLibraryRecordCommand(app *AppContext, action string) *cobra.Command {
	var source string
	var protectedOnly bool
	var expectedRoot string
	cmd := &cobra.Command{
		Use: action, Hidden: true, Short: "SSH plumbing for local append-only source records", Args: libraryArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if source == "" && !protectedOnly {
				return withExitCode(exitcode.InvalidUsage, errors.New("--source is required"))
			}
			if source != "" && protectedOnly {
				return withExitCode(exitcode.InvalidUsage, errors.New("specify --source or --protected-only"))
			}
			cfg, err := loadConfig(app)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			encoder := json.NewEncoder(app.IO.Out)
			if action == "ids" {
				var resp librarysync.IDsResponse
				if protectedOnly {
					resp, err = librarysync.ProtectedRecordPaths(cfg, expectedRoot)
				} else {
					resp, err = librarysync.AppendOnlyIDs(cfg, source)
				}
				if err != nil {
					return err
				}
				return encoder.Encode(resp)
			}
			if app.Opts.DryRun {
				return withExitCode(exitcode.InvalidUsage, errors.New("use append-only sync --dry-run to preview recording"))
			}
			var entries []librarysync.RecordEntry
			decoder := json.NewDecoder(app.IO.In)
			decoder.DisallowUnknownFields()
			if decoder.Decode(&entries) != nil || entries == nil || decoder.Decode(new(any)) != io.EOF {
				return withExitCode(exitcode.InvalidUsage, errors.New("invalid append-only manifest"))
			}
			record := librarysync.PreviewAppendOnly
			if action == "record" {
				record = librarysync.RecordAppendOnly
			}
			results := record(cfg, source, entries)
			if err := encoder.Encode(results); err != nil {
				return err
			}
			for _, r := range results {
				if r.IDNotRecorded != "" {
					return withExitCode(exitcode.PartialSuccess, errors.New("append-only ID not recorded"))
				}
			}
			return nil
		},
	}
	if action == "ids" {
		cmd.Flags().StringVar(&expectedRoot, "expect-root", "", "Check the peer library root before returning protected paths")
		cmd.Flags().BoolVar(&protectedOnly, "protected-only", false, "Return only protected library paths")
	}
	cmd.Flags().StringVar(&source, "source", "", "Append-only source ID")
	return cmd
}

func newLibraryReceiveCommand(app *AppContext) *cobra.Command {
	var source string
	cmd := &cobra.Command{
		Use: "receive", Hidden: true, Short: "SSH plumbing to receive one append-only file and record its ID",
		Args: libraryArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if source == "" {
				return withExitCode(exitcode.InvalidUsage, errors.New("--source is required"))
			}
			if app.Opts.DryRun {
				return withExitCode(exitcode.InvalidUsage, errors.New("append-only receive does not support --dry-run"))
			}
			cfg, err := loadConfig(app)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			br := bufio.NewReader(app.IO.In)
			req, err := readReceiveHeader(br)
			if err != nil {
				return withExitCode(exitcode.InvalidUsage, err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), interruptSignals()...)
			defer stop()
			res, err := librarysync.ReceiveAppendOnly(ctx, cfg, source, req, br)
			if err != nil {
				return libraryRunError(err)
			}
			if err := json.NewEncoder(app.IO.Out).Encode(res); err != nil {
				return err
			}
			if res.IDNotRecorded != "" {
				return withExitCode(exitcode.PartialSuccess, errors.New("append-only ID not recorded"))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&source, "source", "", "Append-only source ID")
	return cmd
}

func readReceiveHeader(br *bufio.Reader) (librarysync.ReceiveRequest, error) {
	const maxHeader = 64 * 1024
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxHeader {
			return librarysync.ReceiveRequest{}, errors.New("invalid append-only receive header")
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return librarysync.ReceiveRequest{}, errors.New("invalid append-only receive header")
		}
	}
	type rawReceive struct {
		RelativePath *string `json:"relative_path"`
		SHA256       *string `json:"sha256"`
		Size         *int64  `json:"size"`
		ProviderID   *string `json:"provider_id"`
	}
	var raw rawReceive
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if dec.Decode(&raw) != nil || dec.Decode(new(any)) != io.EOF ||
		raw.RelativePath == nil || raw.SHA256 == nil || raw.Size == nil || raw.ProviderID == nil {
		return librarysync.ReceiveRequest{}, errors.New("invalid append-only receive header")
	}
	return librarysync.ReceiveRequest{
		RelativePath: *raw.RelativePath,
		SHA256:       *raw.SHA256,
		Size:         *raw.Size,
		ProviderID:   *raw.ProviderID,
	}, nil
}

func newLibraryPublicationCommand(app *AppContext, action string) *cobra.Command {
	discover := action == "discover"
	retry := action == "retry-playback"
	var selected, saveApproval, phone bool
	command := &cobra.Command{
		Use: action + " <source-id>", Short: "Publish verified downloads and report playback as JSON",
		Args: libraryArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if app.Opts.DryRun || !cmd.Flags().Changed("config") || !filepath.IsAbs(app.Opts.ConfigPath) {
				return withExitCode(exitcode.InvalidUsage, errors.New("library "+action+" requires an absolute --config and does not support --dry-run"))
			}
			if saveApproval && (!selected || args[0] != engine.LikesSourceID) {
				return withExitCode(exitcode.InvalidUsage, errors.New("--save-approval requires --selection-stdin and the "+engine.LikesSourceID+" source"))
			}
			cfg, err := config.LoadPublicationConfig(app.Opts.ConfigPath)
			if err != nil || cfg.Defaults.StateDir == "" {
				return withExitCode(exitcode.InvalidConfig, errors.New("publication requires a dedicated configuration and state directory"))
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), interruptSignals()...)
			defer stop()
			syncer := engine.NewSyncer(map[string]engine.Adapter{"deemix": deemix.New(), "scdl": scdl.New()}, engine.NewSubprocessRunner(nil, io.Discard, io.Discard), nil)
			var request *engine.PublicationRequest
			if discover || retry || cmd.Flags().Changed("selection-stdin") {
				if len(cfg.Sources) != 1 {
					return withExitCode(exitcode.InvalidConfig, errors.New("expected one publication source"))
				}
				var revision string
				var ids []string
				events := app.IO.Out
				if !discover {
					if !retry && !selected {
						return withExitCode(exitcode.InvalidUsage, errors.New("selection cannot be disabled"))
					}
					events = app.IO.ErrOut
					revision, ids, err = readSelection(app.IO.In)
					if err != nil {
						return withExitCode(exitcode.InvalidUsage, errors.New("expected an explicit track selection"))
					}
				}
				request, err = engine.NewPublicationRequest(cfg.Sources[0], revision, ids, events)
				if err != nil {
					return withExitCode(exitcode.InvalidUsage, err)
				}
				request.RetryPlayback = retry
				request.SaveApproval = saveApproval
			}
			var result librarysync.Publication
			if phone {
				if retry || saveApproval || (!discover && !selected) || librarysync.ValidatePhoneConfig(cfg, args[0]) != nil {
					return withExitCode(exitcode.InvalidConfig, errors.New("expected a dedicated phone source and explicit selection"))
				}
				release, errLock := lockPhone(cfg)
				if errLock != nil {
					return errLock
				}
				defer release()
				if err = request.BindPhone(cfg, cfg.Sources[0]); err == nil {
					result, err = librarysync.PublishPhone(ctx, cfg, args[0], syncer, request)
				}
				if err != nil && !errors.Is(err, engine.ErrDiscoveryChanged) {
					return errors.New("phone source unavailable or history could not be verified")
				}
			} else {
				result, err = librarysync.PublishPlaylist(ctx, cfg, args[0], syncer, request)
			}
			if err != nil {
				// Provider errors can contain arbitrary lines. Keep them out of
				// the selected transfer stream while preserving the exit code.
				if selected {
					if errors.Is(err, engine.ErrDiscoveryChanged) {
						return engine.ErrDiscoveryChanged
					}
					return withExitCode(mapExitCode(libraryRunError(err)), errors.New("selected publication failed"))
				}
				return libraryRunError(err)
			}
			if discover {
				return nil
			}
			return json.NewEncoder(app.IO.Out).Encode(result)
		},
	}
	if !retry {
		command.Flags().BoolVar(&phone, "phone", false, "Use the selected phone source and verified Mac handoff")
	}
	if discover {
		command.Short = "List track metadata and eligibility as NDJSON"
	} else if retry {
		command.Short = "Verify playback for existing tracks selected on stdin"
	} else {
		command.Flags().BoolVar(&selected, "selection-stdin", false, "Read a discovery revision and selected track IDs from stdin")
		command.Flags().BoolVar(&saveApproval, "save-approval", false, "Save the approved Likes and their feed positions in the state directory before transferring")
	}
	return command
}

// Reject duplicate object keys as well as duplicate IDs. No partial parse can
// authorize a transfer.
func readSelection(in io.Reader) (string, []string, error) {
	const limit = 1 << 20
	invalid := errors.New("invalid selection")
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil || len(data) > limit {
		return "", nil, invalid
	}
	d := json.NewDecoder(bytes.NewReader(data))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return "", nil, invalid
	}
	var revision string
	var ids []string
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return "", nil, invalid
		}
		switch key {
		case "revision":
			if revision != "" || d.Decode(&revision) != nil || revision == "" {
				return "", nil, invalid
			}
		case "ids":
			if ids != nil || d.Decode(&ids) != nil || len(ids) == 0 {
				return "", nil, invalid
			}
		default:
			return "", nil, invalid
		}
	}
	if _, err := d.Token(); err != nil || d.Decode(new(any)) != io.EOF || revision == "" || len(ids) == 0 {
		return "", nil, invalid
	}
	return revision, ids, nil
}
