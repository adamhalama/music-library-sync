package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	workflows "github.com/jaa/update-downloads/internal/app"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/jaa/update-downloads/internal/rekordbox/sourceimport"
	"github.com/spf13/cobra"
)

func newRekordboxImportLikesCommand(app *AppContext) *cobra.Command {
	var approval, recent, skip, restore string
	var force, analyse bool
	cmd := &cobra.Command{
		Use:   "import-likes",
		Short: "Import approved SoundCloud Likes at Date Added values reserved for the batch",
		Long: strings.TrimSpace(`
Reserves one Date Added for every Like in an approval written by
"udl library publish soundcloud-likes --selection-stdin --save-approval", then
imports the tracks whose verified files have arrived. A Like that arrives later
uses its reserved date, between the tracks approved around it. Existing rows
never change.

Run it without --approval to retry the Likes already reserved. The source,
music folder and Rekordbox library come from the configuration. The worker's
state file and the .verified.json file beside it must be at the source's
state_file path.

--recent-manifest takes the batches and verified files recorded by the Mac
helper instead of an approval and the worker's record. It reserves every batch,
including Likes that failed to download, and handles those batches only. With
--analyse it then analyses the imported tracks that have no analysis yet. Run
the same command again after an interruption. See docs/recent-import.md.

Use --dry-run to preview. A real run needs Rekordbox and RBxport closed and
writes a full backup of the Rekordbox directory before importing.`),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, name := range []string{"approval", "recent-manifest", "skip", "restore"} {
				if cmd.Flags().Changed(name) && cmd.Flag(name).Value.String() == "" {
					return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--%s needs a value", name))
				}
			}
			if analyse && recent == "" {
				return withExitCode(exitcode.InvalidUsage, errors.New("--analyse needs --recent-manifest"))
			}
			cfg, err := loadConfig(app)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			rbCfg, err := loadRekordboxSyncConfig(app, cfg)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			cfg = configWithRekordboxSyncDefaults(cfg, rbCfg)
			useCase := workflows.RekordboxLikesImportUseCase{}
			if id := skip + restore; id != "" {
				if err := useCase.SetSkipped(cfg, id, skip != "", app.Opts.DryRun); err != nil {
					return withExitCode(exitcode.RuntimeFailure, err)
				}
				state := sourceimport.SlotReserved
				if skip != "" {
					state = sourceimport.SlotSkipped
				}
				if app.Opts.JSON {
					return json.NewEncoder(app.IO.Out).Encode(map[string]any{"dry_run": app.Opts.DryRun, "soundcloud_id": id, "state": state})
				}
				if app.Opts.DryRun {
					fmt.Fprintln(app.IO.Out, "Dry run: nothing was changed.")
				}
				fmt.Fprintf(app.IO.Out, "SoundCloud Like %s: %s. Its Date Added stays reserved.\n", id, state)
				return nil
			}

			ctx := cmd.Context()
			req := workflows.RekordboxLikesImportRequest{Config: cfg, ApprovalPath: approval, RecentManifestPath: recent, Analyse: analyse}
			plan, err := useCase.Plan(ctx, req)
			if err != nil {
				return withExitCode(exitcode.RuntimeFailure, err)
			}
			// A recent run without changes can still owe receipts or an analysis.
			if app.Opts.DryRun || !plan.HasChanges() && recent == "" {
				if app.Opts.JSON {
					payload := map[string]any{"dry_run": app.Opts.DryRun, "plan": plan}
					if recent != "" {
						payload["receipts"] = plan.Receipts()
					}
					_ = json.NewEncoder(app.IO.Out).Encode(payload)
				} else {
					printLikesImportPlan(app, plan)
					if app.Opts.DryRun {
						fmt.Fprintln(app.IO.Out, "Dry run: no dates reserved, no backup or database changes written.")
					} else {
						fmt.Fprintln(app.IO.Out, "Nothing to write.")
					}
				}
				return likesImportOutcome(plan)
			}
			if !app.Opts.JSON {
				printLikesImportPlan(app, plan)
			}
			if !force && (plan.HasChanges() || analyse) {
				if app.Opts.NoInput || !isTTY(os.Stdin) {
					return withExitCode(exitcode.InvalidUsage, errors.New("--force is required without an interactive terminal"))
				}
				question := fmt.Sprintf("Save the reserved dates and write %d imports to Rekordbox?", plan.Count(sourceimport.OutcomeImport))
				if analyse {
					question = fmt.Sprintf("Save the reserved dates, write %d imports to Rekordbox and analyse the tracks without an analysis?", plan.Count(sourceimport.OutcomeImport))
				}
				ok, err := promptYesNoDefault(app, question, false)
				if err != nil {
					return withExitCode(exitcode.RuntimeFailure, err)
				}
				if !ok {
					fmt.Fprintln(app.IO.Out, "Import canceled.")
					return nil
				}
			}
			result, err := useCase.Apply(ctx, req, plan)
			if err != nil {
				if result.BackupPath != "" {
					fmt.Fprintf(app.IO.ErrOut, "Backup written: %s\n", result.BackupPath)
				}
				return withExitCode(exitcode.RuntimeFailure, err)
			}
			if app.Opts.JSON {
				payload := map[string]any{"applied": plan.HasChanges(), "imported": result.Imported, "backup_path": result.BackupPath, "plan": plan}
				if recent != "" {
					payload["receipts"] = result.Receipts
				}
				if result.Analysis != nil {
					payload["analysis"] = result.Analysis
				}
				printRekordboxWriteJSON(app, payload, result.BackupPrune)
			} else {
				if result.BackupPath != "" {
					printRekordboxBackup(app, result.BackupPath, result.BackupPrune)
				}
				fmt.Fprintf(app.IO.Out, "Imported %d approved Likes at their reserved dates.\n", result.Imported)
				if result.Analysis != nil {
					printAnalysis(app, workflows.RekordboxAnalysisResult{Tracks: result.Analysis.Tracks})
				}
			}
			return errors.Join(likesAnalysisError(result.Analysis), likesImportOutcome(plan))
		},
	}
	cmd.Flags().StringVar(&approval, "approval", "", "Approval file saved by the worker; reserves dates for its Likes")
	cmd.Flags().StringVar(&recent, "recent-manifest", "", "Private JSON file from the Mac helper with prepared batches and verified files")
	cmd.Flags().BoolVar(&analyse, "analyse", false, "Analyse this manifest's imported tracks that have no analysis yet")
	cmd.Flags().StringVar(&skip, "skip", "", "Pause one reserved SoundCloud ID and keep its date")
	cmd.Flags().StringVar(&restore, "restore", "", "Resume a skipped SoundCloud ID at its reserved date")
	cmd.Flags().BoolVar(&force, "force", false, "Write without an interactive confirmation")
	cmd.MarkFlagsMutuallyExclusive("approval", "recent-manifest", "skip", "restore")
	return cmd
}

// likesAnalysisError keeps an analysis problem distinct from a failed import,
// except when the library itself needs its backup.
func likesAnalysisError(outcome *workflows.LikesAnalysisOutcome) error {
	if outcome == nil || outcome.Status == workflows.LikesAnalysisComplete {
		return nil
	}
	detail := outcome.Error
	if detail == "" {
		detail = "some tracks failed; run the command again to retry them"
	}
	if outcome.Status == workflows.LikesAnalysisAborted {
		return withExitCode(exitcode.RuntimeFailure, errors.New(detail))
	}
	return withExitCode(exitcode.PartialSuccess, fmt.Errorf("the import is saved, but its analysis is %s: %s", outcome.Status, detail))
}

func printLikesImportPlan(app *AppContext, plan workflows.RekordboxLikesImportPlan) {
	out := app.IO.Out
	fmt.Fprintf(out, "Source: %s\nRekordbox: %s\n", plan.SourceID, plan.DBDir)
	if plan.ApprovalDigest != "" {
		state := "already reserved"
		if plan.NewBatch {
			state = "new"
		}
		fmt.Fprintf(out, "Approval: %s (%s)\n", plan.ApprovalDigest, state)
	}
	for _, row := range plan.Rows {
		if row.Outcome == sourceimport.OutcomeImported {
			continue
		}
		date := ""
		if row.CreatedAt != "" {
			date = localDateAdded(row.CreatedAt)
		}
		name := row.SoundCloudID
		if row.Path != "" {
			name += "  " + filepath.Base(row.Path)
		}
		if row.Reason != "" {
			name += "  [" + row.Reason + "]"
		}
		fmt.Fprintf(out, "  %-12s  %-19s  %s\n", strings.ReplaceAll(row.Outcome, "_", " "), date, name)
	}
	fmt.Fprintf(out, "Import: %d  recover: %d  waiting: %d  skipped: %d  refused: %d  not reserved: %d  already imported: %d\n",
		plan.Count(sourceimport.OutcomeImport), plan.Count(sourceimport.OutcomeRecover), plan.Count(sourceimport.OutcomeWaiting), plan.Count(sourceimport.OutcomeSkipped),
		plan.Count(sourceimport.OutcomeRefused), plan.Count(sourceimport.OutcomeNotReserved), plan.Count(sourceimport.OutcomeImported))
	for _, warning := range plan.Warnings {
		fmt.Fprintf(app.IO.ErrOut, "WARN: %s\n", warning)
	}
}

func likesImportOutcome(plan workflows.RekordboxLikesImportPlan) error {
	if n := plan.Count(sourceimport.OutcomeRefused) + plan.Count(sourceimport.OutcomeNotReserved); n > 0 {
		return withExitCode(exitcode.PartialSuccess, fmt.Errorf("%d approved Likes were not imported at a reserved date", n))
	}
	return nil
}
