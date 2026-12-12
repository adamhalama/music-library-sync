package cli

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/jaa/update-downloads/internal/app"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/songchange"
)

type cliInteraction struct {
	app        *AppContext
	defaults   config.Defaults
	sourceByID map[string]config.Source
	planLimit  int
	planWindow engine.PlanWindow
	dryRun     bool
}

func (i cliInteraction) Confirm(prompt string, defaultYes bool) (bool, error) {
	return promptYesNoDefault(i.app, prompt, defaultYes)
}

func (i cliInteraction) Input(prompt string) (string, error) {
	return promptLine(i.app, prompt)
}

func (i cliInteraction) SelectRows(sourceID string, rows []engine.PlanRow) (engine.PlanSelectionResult, error) {
	source, ok := i.sourceByID[sourceID]
	if !ok {
		source.ID = sourceID
	}
	details := buildPlanSourceDetails(source, i.defaults, i.planLimit, effectiveCLIPlanWindow(source, i.planWindow), i.dryRun)
	selected, canceled, err := runPlanSelector(i.app, details, rows)
	if err != nil {
		return engine.PlanSelectionResult{}, err
	}
	manifest, err := engine.BuildExecutionManifest(sourceID, rows, selected, engine.DownloadOrderForSource(source), engine.SoundCloudEnumerationOldestFirst(source))
	if err != nil {
		return engine.PlanSelectionResult{}, err
	}
	return engine.PlanSelectionResult{
		Manifest: manifest,
		Canceled: canceled,
	}, nil
}

func buildCLIInteraction(appCtx *AppContext, cfg config.Config, planLimit int, planWindow engine.PlanWindow, dryRun bool) app.Interaction {
	sourceByID := map[string]config.Source{}
	for _, source := range cfg.Sources {
		sourceByID[source.ID] = source
	}
	return cliInteraction{
		app:        appCtx,
		defaults:   cfg.Defaults,
		sourceByID: sourceByID,
		planLimit:  planLimit,
		planWindow: planWindow,
		dryRun:     dryRun,
	}
}

func songPromptInput(app *AppContext) *os.File {
	input, ok := app.IO.In.(*os.File)
	if app.Opts.NoInput || !ok || !term.IsTerminal(input.Fd()) {
		return nil
	}
	return input
}

func cliSongConfirmer(app *AppContext) songchange.Confirmer {
	if app.Opts.JSON {
		return nil
	}
	input := songPromptInput(app)
	if input == nil {
		return nil
	}
	return func(prompt string, _ bool) (bool, error) {
		fmt.Fprintf(app.IO.ErrOut, "%s [y/N]: ", prompt)
		line, err := bufio.NewReader(input).ReadString('\n')
		response := strings.ToLower(strings.TrimSpace(line))
		return response == "y" || response == "yes", err
	}
}

func effectiveCLIPlanWindow(source config.Source, window engine.PlanWindow) engine.PlanWindow {
	if window == "" {
		return engine.DefaultPlanWindowForSource(source)
	}
	return engine.NormalizePlanWindow(window)
}
