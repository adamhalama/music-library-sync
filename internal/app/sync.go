package app

import (
	"context"
	"fmt"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/librarysync"
	"github.com/jaa/update-downloads/internal/output"
	"github.com/jaa/update-downloads/internal/songchange"
)

type SyncRequest struct {
	SourceIDs          []string
	DryRun             bool
	TimeoutOverride    time.Duration
	Plan               bool
	FreeDLCapture      bool
	PlanLimit          int
	PlanWindow         engine.PlanWindow
	PlanWindowBySource map[string]engine.PlanWindow
	AskOnExisting      bool
	AskOnExistingSet   bool
	ScanGaps           bool
	NoPreflight        bool
	AllowPrompt        bool
	TrackStatus        engine.TrackStatusMode
	ConfirmSongChanges songchange.Confirmer
}

type SyncUseCase struct {
	Registry map[string]engine.Adapter
	Runner   engine.ExecRunner
	Emitter  output.EventEmitter
}

func (u SyncUseCase) Run(ctx context.Context, cfg config.Config, req SyncRequest, interaction Interaction) (engine.SyncResult, error) {
	if interaction == nil {
		interaction = NoopInteraction{}
	}

	syncer := engine.NewSyncer(u.Registry, u.Runner, u.Emitter)
	result, err := syncer.Sync(ctx, cfg, engine.SyncOptions{
		SourceIDs:          req.SourceIDs,
		DryRun:             req.DryRun,
		TimeoutOverride:    req.TimeoutOverride,
		Plan:               req.Plan,
		FreeDLCapture:      req.FreeDLCapture,
		PlanLimit:          req.PlanLimit,
		PlanWindow:         req.PlanWindow,
		PlanWindowBySource: req.PlanWindowBySource,
		AskOnExisting:      req.AskOnExisting,
		AskOnExistingSet:   req.AskOnExistingSet,
		ScanGaps:           req.ScanGaps,
		NoPreflight:        req.NoPreflight,
		AllowPrompt:        req.AllowPrompt,
		ConfirmSongChanges: req.ConfirmSongChanges,
		SelectPlanRows: func(sourceID string, rows []engine.PlanRow) (engine.PlanSelectionResult, error) {
			return interaction.SelectRows(sourceID, rows)
		},
		PromptOnExisting: func(sourceID string, preflight engine.SoundCloudPreflight) (bool, error) {
			prompt := fmt.Sprintf("[%s] Existing track found at position %d of %d. Continue scanning for gaps?", sourceID, preflight.FirstExistingIndex, preflight.RemoteTotal)
			return interaction.Confirm(prompt, false)
		},
		PromptOnSpotifyAuth: func(sourceID string) (bool, error) {
			return interaction.Confirm(fmt.Sprintf("[%s] Spotify login required. Open browser now?", sourceID), true)
		},
		PromptOnDeemixARL: func(sourceID string) (string, error) {
			return interaction.Input(fmt.Sprintf("[%s] Enter your Deezer ARL for deemix", sourceID))
		},
		TrackStatus: req.TrackStatus,
	})
	if err == nil && ctx.Err() == nil && !req.DryRun && !result.Interrupted &&
		result.Succeeded > 0 && result.Failed == 0 && result.DependencyFailures == 0 &&
		cfg.LibrarySync != nil && cfg.LibrarySync.Navidrome.ScanAfterSync {
		u.scanAfterSync(ctx, cfg)
	}
	return result, err
}

func (u SyncUseCase) scanAfterSync(ctx context.Context, cfg config.Config) {
	emit := func(level output.Level, message string) {
		if u.Emitter != nil {
			_ = u.Emitter.Emit(output.Event{
				Timestamp: time.Now(), Level: level, Event: "library_scan_after_sync", Message: message,
			})
		}
	}
	options := librarysync.ScanOptions{OnWait: func(message string) { emit(output.LevelInfo, message) }}
	scanner, err := librarysync.NewScanner(cfg, options)
	if err == nil {
		var result librarysync.ScanResult
		result, err = scanner.Run(ctx, options)
		if result.Warning != "" {
			emit(output.LevelWarn, result.Warning)
		}
	}
	if err != nil {
		emit(output.LevelWarn, fmt.Sprintf("Navidrome scan after sync failed: %v", err))
	}
}
