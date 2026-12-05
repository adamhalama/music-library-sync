package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/adapters/deemix"
	"github.com/jaa/update-downloads/internal/adapters/scdl"
	"github.com/jaa/update-downloads/internal/adapters/scdlfreedl"
	"github.com/jaa/update-downloads/internal/adapters/spotdl"
	workflows "github.com/jaa/update-downloads/internal/app"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/jaa/update-downloads/internal/output"
	"github.com/spf13/cobra"
)

func newSyncCommand(app *AppContext) *cobra.Command {
	var sourceIDs []string
	var timeout time.Duration
	var askOnExisting bool
	var scanGaps bool
	var noPreflight bool
	var plan bool
	var planLimit int
	var planWindow string
	var progressMode string
	var preflightSummaryMode string
	var trackStatusMode string

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Run enabled sources in deterministic order",
		Long: strings.TrimSpace(`
Run enabled sources in deterministic order.

Operational notes:
- SoundCloud sync for adapter.kind=scdl uses SCDL_CLIENT_ID when set, otherwise falls back to the managed macOS Keychain entry.
- For Spotify, adapter.kind=deemix is recommended when available.
- Legacy spotdl can be throttled when using shared/default Spotify app credentials; use user-owned credentials.
- If spotdl auth retry happens and --headless is enabled, rerun without --headless for browser-led OAuth.
`),
		Example: strings.TrimSpace(`
  udl sync
  udl sync --dry-run
  udl sync --source soundcloud-likes --scan-gaps
  udl sync --source spotify-legacy --timeout 20m -v
`),
		RunE: func(cmd *cobra.Command, args []string) error {
			parsedProgressMode, err := parseProgressMode(progressMode)
			if err != nil {
				return withExitCode(exitcode.InvalidUsage, err)
			}
			parsedPreflightSummaryMode, err := parsePreflightSummaryMode(preflightSummaryMode)
			if err != nil {
				return withExitCode(exitcode.InvalidUsage, err)
			}
			parsedTrackStatusMode, err := parseTrackStatusMode(trackStatusMode)
			if err != nil {
				return withExitCode(exitcode.InvalidUsage, err)
			}
			if planLimit < 0 {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("invalid --plan-limit %d (must be >= 0; 0 means unlimited)", planLimit))
			}
			if cmd.Flags().Changed("plan-limit") && !plan {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--plan-limit requires --plan"))
			}
			parsedPlanWindow, err := parsePlanWindow(planWindow)
			if err != nil {
				return withExitCode(exitcode.InvalidUsage, err)
			}
			if cmd.Flags().Changed("plan-window") && !plan {
				return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--plan-window requires --plan"))
			}
			if plan {
				if app.Opts.JSON {
					return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--plan cannot be used with --json"))
				}
				if app.Opts.NoInput {
					return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--plan cannot be used with --no-input"))
				}
				if cmd.Flags().Changed("scan-gaps") {
					return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--plan cannot be combined with --scan-gaps"))
				}
				if cmd.Flags().Changed("ask-on-existing") {
					return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--plan cannot be combined with --ask-on-existing"))
				}
				if cmd.Flags().Changed("no-preflight") {
					return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--plan cannot be combined with --no-preflight"))
				}
				if !isTTY(os.Stdin) || !isTTY(os.Stdout) {
					return withExitCode(exitcode.InvalidUsage, fmt.Errorf("--plan requires an interactive TTY on stdin and stdout"))
				}
			}

			cfg, err := loadConfig(app)
			if err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}
			warnDeprecatedSpotDL(app, cfg)
			if err := config.Validate(cfg); err != nil {
				return withExitCode(exitcode.InvalidConfig, err)
			}

			humanStdout := app.IO.Out
			humanStderr := app.IO.ErrOut
			runnerStdout := app.IO.Out
			runnerStderr := app.IO.ErrOut
			var compactWriter *output.CompactLogWriter
			if app.Opts.JSON {
				runnerStdout = app.IO.ErrOut
			} else if app.Opts.Quiet {
				runnerStdout = io.Discard
				runnerStderr = io.Discard
			} else if !app.Opts.Verbose {
				interactive := output.SupportsInPlaceUpdates(app.IO.Out)
				switch parsedProgressMode {
				case "always":
					interactive = true
				case "never":
					interactive = false
				}
				compactWriter = output.NewCompactLogWriterWithOptions(app.IO.Out, output.CompactLogOptions{
					Interactive:      interactive,
					PreflightSummary: parsedPreflightSummaryMode,
					TrackStatus:      string(parsedTrackStatusMode),
				})
				humanStdout = compactWriter
				runnerStdout = compactWriter
				runnerStderr = compactWriter
			}

			var emitter output.EventEmitter
			if app.Opts.JSON {
				emitter = output.NewJSONEmitter(app.IO.Out)
			} else {
				humanEmitter := output.NewHumanEmitter(humanStdout, humanStderr, app.Opts.Quiet, app.Opts.Verbose)
				if compactWriter != nil {
					emitter = output.NewObservingEmitter(compactWriter, humanEmitter)
				} else {
					emitter = humanEmitter
				}
			}
			runner := engine.NewSubprocessRunner(app.IO.In, runnerStdout, runnerStderr)

			registry := map[string]engine.Adapter{
				"deemix":      deemix.New(),
				"spotdl":      spotdl.New(),
				"scdl":        scdl.New(),
				"scdl-freedl": scdlfreedl.New(),
			}
			useCase := workflows.SyncUseCase{
				Registry: registry,
				Runner:   runner,
				Emitter:  emitter,
			}

			ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
			defer stop()

			interaction := buildCLIInteraction(app, cfg, planLimit, parsedPlanWindow, app.Opts.DryRun)
			result, runErr := useCase.Run(ctx, cfg, workflows.SyncRequest{
				SourceIDs:          sourceIDs,
				DryRun:             app.Opts.DryRun,
				TimeoutOverride:    timeout,
				Plan:               plan,
				PlanLimit:          planLimit,
				PlanWindow:         parsedPlanWindow,
				AskOnExisting:      askOnExisting,
				AskOnExistingSet:   cmd.Flags().Changed("ask-on-existing"),
				ScanGaps:           scanGaps,
				NoPreflight:        noPreflight,
				AllowPrompt:        !app.Opts.NoInput && !app.Opts.JSON && isTTY(os.Stdin),
				TrackStatus:        parsedTrackStatusMode,
				ConfirmSongChanges: cliSongConfirmer(app),
			}, interaction)
			if runErr != nil {
				var selectionErr *engine.SelectionError
				switch {
				case errors.As(runErr, &selectionErr):
					return withExitCode(exitcode.InvalidUsage, runErr)
				case errors.Is(runErr, engine.ErrInterrupted):
					return withExitCode(exitcode.Interrupted, runErr)
				default:
					return withExitCode(exitcode.RuntimeFailure, runErr)
				}
			}

			if result.DependencyFailures > 0 {
				return withExitCode(exitcode.MissingDependency, fmt.Errorf("sync finished with dependency failures (%d)", result.DependencyFailures))
			}
			if len(result.KeptSongs) > 0 && result.Failed == 0 {
				return withExitCode(exitcode.PartialSuccess, fmt.Errorf("sync kept %d song file(s)", len(result.KeptSongs)))
			}
			if result.Failed > 0 {
				return withExitCode(exitcode.PartialSuccess, fmt.Errorf("sync finished with failed sources (%d)", result.Failed))
			}
			return nil
		},
	}

	cmd.Flags().StringArrayVar(&sourceIDs, "source", nil, "Run only selected source id (repeatable)")
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "Override per-source command timeout (e.g. 10m, 1h)")
	cmd.Flags().BoolVar(&askOnExisting, "ask-on-existing", false, "Prompt once when first existing track is found and optionally continue with gap scan")
	cmd.Flags().BoolVar(&scanGaps, "scan-gaps", false, "Continue full remote scan to fill archive and local-file gaps")
	cmd.Flags().BoolVar(&noPreflight, "no-preflight", false, "Skip remote preflight diff stage for supported adapters")
	cmd.Flags().BoolVar(&plan, "plan", false, "Interactive plan mode for selecting tracks to download (supported: soundcloud/scdl, spotify/deemix)")
	cmd.Flags().IntVar(&planLimit, "plan-limit", 10, "Per-source remote track check limit in --plan mode (0 = unlimited)")
	cmd.Flags().StringVar(&planWindow, "plan-window", "", "Which remote tracks enter --plan: first or latest (default: latest for spotify/deemix, first otherwise)")
	cmd.Flags().StringVar(&progressMode, "progress", "auto", "Progress rendering mode: auto, always, or never")
	cmd.Flags().StringVar(&preflightSummaryMode, "preflight-summary", "auto", "Preflight summary output: auto, always, or never")
	cmd.Flags().StringVar(&trackStatusMode, "track-status", "names", "Per-track status output: names, count, or none")
	return cmd
}

func parsePlanWindow(raw string) (engine.PlanWindow, error) {
	mode := strings.TrimSpace(strings.ToLower(raw))
	switch mode {
	case "":
		return "", nil
	case string(engine.PlanWindowFirst):
		return engine.PlanWindowFirst, nil
	case string(engine.PlanWindowLatest):
		return engine.PlanWindowLatest, nil
	default:
		return "", fmt.Errorf("invalid --plan-window %q (expected: first, latest)", raw)
	}
}

func parseProgressMode(raw string) (string, error) {
	mode := strings.TrimSpace(strings.ToLower(raw))
	switch mode {
	case "", "auto", "always", "never":
		if mode == "" {
			return "auto", nil
		}
		return mode, nil
	default:
		return "", fmt.Errorf("invalid --progress mode %q (expected: auto, always, never)", raw)
	}
}

func parsePreflightSummaryMode(raw string) (string, error) {
	mode := strings.TrimSpace(strings.ToLower(raw))
	switch mode {
	case "", output.CompactPreflightAuto, output.CompactPreflightAlways, output.CompactPreflightNever:
		if mode == "" {
			return output.CompactPreflightAuto, nil
		}
		return mode, nil
	default:
		return "", fmt.Errorf("invalid --preflight-summary mode %q (expected: auto, always, never)", raw)
	}
}

func parseTrackStatusMode(raw string) (engine.TrackStatusMode, error) {
	mode := strings.TrimSpace(strings.ToLower(raw))
	switch mode {
	case "", string(engine.TrackStatusNames), string(engine.TrackStatusCount), string(engine.TrackStatusNone):
		if mode == "" {
			return engine.TrackStatusNames, nil
		}
		return engine.TrackStatusMode(mode), nil
	default:
		return "", fmt.Errorf("invalid --track-status mode %q (expected: names, count, none)", raw)
	}
}
