package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/jaa/update-downloads/internal/config"
)

type SCDLPlanProvider struct{}

func NewSCDLPlanProvider() *SCDLPlanProvider {
	return &SCDLPlanProvider{}
}

type scdlSourcePlan struct {
	rows                 []PlanRow
	sourceForExec        config.Source
	preflight            SoundCloudPreflight
	tracks               []soundCloudRemoteTrack
	state                soundCloudSyncState
	statePath            string
	knownGapIDs          map[string]struct{}
	newIDs               idSet
	archivePath          string
	canRemoveDeparted    bool
	departuresUnverified error
	departureTracks      []soundCloudRemoteTrack
	listedTracks         []soundCloudRemoteTrack
}

func (p *SCDLPlanProvider) Build(
	ctx context.Context,
	cfg config.Config,
	source config.Source,
	opts SyncOptions,
) (SourcePlan, error) {
	ctx, err := prepareSoundCloudSignIn(ctx, source)
	if err != nil {
		return nil, err
	}
	checkDepartures := canCheckSoundCloudDepartures(source, opts)
	limit := opts.PlanLimit
	if checkDepartures {
		ctx = context.WithValue(ctx, completeSoundCloudListKey{}, true)
		limit = 0
	}
	var fullTracks []soundCloudRemoteTrack
	if opts.PlanLimit > 0 {
		fullTracks, err = enumerateSoundCloudTracksWithLimitFn(ctx, source, limit)
	} else {
		fullTracks, err = enumerateSoundCloudTracksFn(ctx, source)
	}
	var departuresUnverified error
	if errors.Is(err, errIncompleteSoundCloudList) {
		departuresUnverified = err
		checkDepartures = false
	} else if err != nil {
		return nil, err
	}
	tracks := fullTracks
	if opts.PlanLimit > 0 && len(tracks) > opts.PlanLimit {
		tracks = tracks[:opts.PlanLimit]
	}
	plan, err := p.buildWithTracks(ctx, cfg, source, opts, tracks, nil, nil)
	if err != nil {
		return nil, err
	}
	if checkDepartures {
		plan.departureTracks = fullTracks
	}
	plan.listedTracks = fullTracks
	plan.canRemoveDeparted = checkDepartures
	plan.departuresUnverified = departuresUnverified
	return plan, nil
}

func (p *SCDLPlanProvider) BuildWithTracks(
	ctx context.Context,
	cfg config.Config,
	source config.Source,
	opts SyncOptions,
	tracks []SoundCloudRemoteTrack,
) (SourcePlan, error) {
	return p.buildWithTracks(ctx, cfg, source, opts, tracks, nil, nil)
}

// BuildWithTracksAndLocalIndex reuses an already-discovered local filename
// index so callers that need richer local metadata do not walk the library twice.
func (p *SCDLPlanProvider) BuildWithTracksAndLocalIndex(
	ctx context.Context,
	cfg config.Config,
	source config.Source,
	opts SyncOptions,
	tracks []SoundCloudRemoteTrack,
	localIndex map[string]int,
	localFiles []SoundCloudLocalFile,
) (SourcePlan, error) {
	return p.buildWithTracks(ctx, cfg, source, opts, tracks, localIndex, localFiles)
}

func (p *SCDLPlanProvider) buildWithTracks(
	ctx context.Context,
	cfg config.Config,
	source config.Source,
	opts SyncOptions,
	tracks []SoundCloudRemoteTrack,
	suppliedLocalIndex map[string]int,
	suppliedLocalFiles []SoundCloudLocalFile,
) (*scdlSourcePlan, error) {
	if source.Type != config.SourceTypeSoundCloud {
		return nil, fmt.Errorf("scdl plan provider only supports soundcloud sources")
	}
	if source.Adapter.Kind != "scdl" && source.Adapter.Kind != "scdl-freedl" {
		return nil, fmt.Errorf("scdl plan provider only supports adapter.kind=scdl or scdl-freedl")
	}

	stateFilePath, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
	if err != nil {
		return nil, fmt.Errorf("resolve state_file: %w", err)
	}

	mode := determineSoundCloudMode(source, opts)
	sourceForExec := source
	sourceForExec.StateFile = stateFilePath
	breakOnExisting := mode == SoundCloudModeBreak
	sourceForExec.Sync.BreakOnExisting = &breakOnExisting
	targetDir, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return nil, fmt.Errorf("resolve target_dir: %w", err)
	}

	stateStage, err := loadSoundCloudStateStage(soundCloudStateStageInput{StateFilePath: stateFilePath})
	if err != nil {
		return nil, fmt.Errorf("parse sync state file: %w", err)
	}

	archiveStage, err := loadSoundCloudArchiveStage(soundCloudArchiveStageInput{
		Source:   source,
		Defaults: cfg.Defaults,
	})
	if err != nil {
		return nil, fmt.Errorf("parse archive file: %w", err)
	}

	needsLocalIndex := !source.Sync.AppendOnly && needsSoundCloudLocalIndex(tracks, stateStage.State, archiveStage.KnownIDs, targetDir)
	localIndex := suppliedLocalIndex
	localFiles := append([]SoundCloudLocalFile(nil), suppliedLocalFiles...)
	if localIndex == nil {
		cacheEnabled := source.Sync.LocalIndexCache != nil && *source.Sync.LocalIndexCache
		localIndexStage, err := loadSoundCloudLocalIndexStage(soundCloudLocalIndexStageInput{
			SourceID:  source.ID,
			TargetDir: targetDir,
			StateDir:  cfg.Defaults.StateDir,
			NeedScan:  needsLocalIndex,
			UseCache:  cacheEnabled,
		})
		if err != nil {
			return nil, fmt.Errorf("build local index: %w", err)
		}
		localIndex = localIndexStage.Index
		localFiles = localIndexStage.Files
	} else if !needsLocalIndex {
		localIndex = map[string]int{}
	}

	planStage := planSoundCloudPreflightStage(soundCloudPlanStageInput{
		RemoteTracks:   tracks,
		State:          stateStage.State,
		ArchiveKnownID: archiveStage.KnownIDs,
		LocalIndex:     localIndex,
		LocalFiles:     localFiles,
		TargetDir:      targetDir,
		Mode:           mode,
		AppendOnly:     source.Sync.AppendOnly,
	})

	rows := make([]PlanRow, 0, len(tracks))
	for i, track := range tracks {
		status := PlanRowAlreadyDownloaded
		if _, ok := planStage.ArchiveGapID[track.ID]; ok {
			status = PlanRowMissingNew
		} else if _, ok := planStage.KnownGapID[track.ID]; ok {
			status = PlanRowMissingKnownGap
		}
		toggleable := status != PlanRowAlreadyDownloaded
		rows = append(rows, PlanRow{
			EnumerationOldestFirst: SoundCloudEnumerationOldestFirst(source),
			Index:                  i + 1,
			RemoteID:               track.ID,
			RemoteURL:              track.URL,
			Title:                  track.Title,
			Status:                 status,
			Toggleable:             toggleable,
			SelectedByDefault:      toggleable,
		})
	}

	return &scdlSourcePlan{
		rows:          rows,
		sourceForExec: sourceForExec,
		preflight:     planStage.Preflight,
		tracks:        append([]soundCloudRemoteTrack{}, tracks...),
		state:         stateStage.State,
		statePath:     stateFilePath,
		knownGapIDs:   copyStringSet(planStage.KnownGapID),
		newIDs:        planStage.ArchiveGapID,
		archivePath:   archiveStage.ArchivePath,
	}, nil
}

func (p *scdlSourcePlan) Rows() []PlanRow {
	return append([]PlanRow{}, p.rows...)
}

func (p *scdlSourcePlan) ApplySelection(manifest ExecutionManifest, opts PlanApplyOptions) (sourcePlanExecution, error) {
	manifest, err := CanonicalizeExecutionManifest(p.sourceForExec.ID, p.rows, manifest, SoundCloudEnumerationOldestFirst(p.sourceForExec))
	if err != nil {
		return sourcePlanExecution{}, err
	}

	indexSet := map[int]struct{}{}
	selectedTrackIDs := map[string]struct{}{}
	for _, idx := range manifest.SelectedIndices {
		indexSet[idx] = struct{}{}
	}
	for _, entry := range manifest.Execution {
		selectedTrackIDs[entry.RemoteID] = struct{}{}
	}

	downloadOrder := NormalizeDownloadOrder(manifest.DownloadOrder)

	plannedTracks := make([]soundCloudRemoteTrack, 0, len(selectedTrackIDs))
	selectedKnownGapIDs := map[string]struct{}{}
	for _, track := range p.tracks {
		if _, ok := selectedTrackIDs[track.ID]; !ok {
			continue
		}
		plannedTracks = append(plannedTracks, track)
		if _, knownGap := p.knownGapIDs[track.ID]; knownGap {
			selectedKnownGapIDs[track.ID] = struct{}{}
		}
	}
	plannedTracks = OrderSoundCloudTracks(p.sourceForExec, plannedTracks, downloadOrder)

	ctx := opts.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	preflight := p.preflight
	plannedTracks, preflight.SkippedLongTracks, preflight.unresolvedDurationIDs = filterLongSoundCloudTracks(ctx, plannedTracks, p.newIDs)
	if ctx.Err() != nil {
		return sourcePlanExecution{}, ErrInterrupted
	}
	for _, track := range preflight.SkippedLongTracks {
		delete(selectedTrackIDs, track.ID)
	}
	orderedSelectedPlaylistIDs := make([]int, 0, len(manifest.Execution))
	for _, entry := range manifest.Execution {
		if _, selected := selectedTrackIDs[entry.RemoteID]; selected {
			orderedSelectedPlaylistIDs = append(orderedSelectedPlaylistIDs, entry.Index)
		}
	}
	preflight.PlannedDownloadCount = len(orderedSelectedPlaylistIDs)

	sourceForExec := p.sourceForExec
	sourceForExec.SelectedPlaylistIDs = orderedSelectedPlaylistIDs
	out := sourcePlanExecution{
		SourceForExec:           sourceForExec,
		SourcePreflight:         &preflight,
		PlannedSoundCloudTracks: plannedTracks,
		DownloadOrder:           downloadOrder,
		StateSwap: soundCloudStateSwap{
			OriginalSyncPath: p.statePath, RemoteTracks: p.departureTracks, listedTracks: p.listedTracks, priorEntries: p.state.Entries, CanRemoveDeparted: p.canRemoveDeparted && !opts.DryRun,
			departuresUnverified: p.departuresUnverified,
		},
	}

	if sourceForExec.Adapter.Kind == "scdl" {
		out.StateSwap.archiveGapRepairs = selectedKnownGapIDs
		return out, nil
	}
	if opts.DryRun || len(orderedSelectedPlaylistIDs) == 0 || sourceForExec.Sync.AppendOnly {
		return out, nil
	}

	tempSyncFile, err := writeFilteredSyncStateFile(p.statePath, soundCloudSyncState{}, nil)
	if err != nil {
		return sourcePlanExecution{}, fmt.Errorf("prepare temporary sync state file: %w", err)
	}
	out.SourceForExec.StateFile = tempSyncFile
	out.StateSwap.OriginalSyncPath = p.statePath
	out.StateSwap.TempSyncPath = tempSyncFile

	if len(selectedKnownGapIDs) == 0 {
		return out, nil
	}

	tempArchiveFile, err := writeFilteredArchiveFile(p.archivePath, selectedKnownGapIDs)
	if err != nil {
		_ = cleanupTempFile(tempSyncFile)
		return sourcePlanExecution{}, fmt.Errorf("prepare temporary archive file: %w", err)
	}

	out.SourceForExec.DownloadArchivePath = tempArchiveFile
	out.StateSwap.OriginalArchivePath = p.archivePath
	out.StateSwap.TempArchivePath = tempArchiveFile
	return out, nil
}

func copyStringSet(source map[string]struct{}) map[string]struct{} {
	out := map[string]struct{}{}
	for key := range source {
		out[key] = struct{}{}
	}
	return out
}
