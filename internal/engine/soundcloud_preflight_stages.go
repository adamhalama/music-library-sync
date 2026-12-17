package engine

import (
	"context"

	"github.com/jaa/update-downloads/internal/config"
)

type soundCloudEnumerateStageInput struct {
	Source config.Source
	Limit  int
}

type soundCloudEnumerateStageResult struct {
	Tracks []soundCloudRemoteTrack
}

func enumerateSoundCloudStage(ctx context.Context, input soundCloudEnumerateStageInput) (soundCloudEnumerateStageResult, error) {
	var (
		tracks []soundCloudRemoteTrack
		err    error
	)
	if input.Limit > 0 {
		tracks, err = enumerateSoundCloudTracksWithLimitFn(ctx, input.Source, input.Limit)
	} else {
		tracks, err = enumerateSoundCloudTracksFn(ctx, input.Source)
	}
	return soundCloudEnumerateStageResult{Tracks: tracks}, err
}

type soundCloudStateStageInput struct {
	StateFilePath string
}

type soundCloudStateStageResult struct {
	State soundCloudSyncState
}

func loadSoundCloudStateStage(input soundCloudStateStageInput) (soundCloudStateStageResult, error) {
	state, err := parseSoundCloudSyncState(input.StateFilePath)
	if err != nil {
		return soundCloudStateStageResult{}, err
	}
	return soundCloudStateStageResult{State: state}, nil
}

type soundCloudArchiveStageInput struct {
	Source   config.Source
	Defaults config.Defaults
}

type soundCloudArchiveStageResult struct {
	ArchivePath string
	KnownIDs    idSet
}

func loadSoundCloudArchiveStage(input soundCloudArchiveStageInput) (soundCloudArchiveStageResult, error) {
	archivePath, err := resolveSoundCloudArchivePath(input.Source, input.Defaults)
	if err != nil {
		return soundCloudArchiveStageResult{}, err
	}
	known, err := parseSoundCloudArchive(archivePath)
	if err != nil {
		return soundCloudArchiveStageResult{}, err
	}
	return soundCloudArchiveStageResult{
		ArchivePath: archivePath,
		KnownIDs:    known,
	}, nil
}

type soundCloudLocalIndexStageInput struct {
	SourceID  string
	TargetDir string
	StateDir  string
	NeedScan  bool
	UseCache  bool
}

type soundCloudLocalIndexStageResult struct {
	Index    map[string]int
	Files    []soundCloudLocalFile
	CacheHit bool
	Scanned  bool
}

func loadSoundCloudLocalIndexStage(input soundCloudLocalIndexStageInput) (soundCloudLocalIndexStageResult, error) {
	result := soundCloudLocalIndexStageResult{Index: map[string]int{}}
	if !input.NeedScan {
		return result, nil
	}

	signature, err := targetDirSignature(input.TargetDir)
	if err != nil {
		signature = ""
	}

	if input.UseCache {
		if cached, hit := loadLocalIndexCache(input.StateDir, input.SourceID, input.TargetDir, signature); hit {
			result.Index = cached
			// The compact cache predates ID-aware matching. Re-read just the
			// filenames so a title plus a mismatched trailing ID cannot match.
			result.Files = scanSoundCloudLocalFiles(input.TargetDir)
			result.CacheHit = true
			return result, nil
		}
	}

	result.Files = scanSoundCloudLocalFiles(input.TargetDir)
	result.Index = localFileTitleCounts(result.Files)
	result.Scanned = true
	if input.UseCache {
		storeLocalIndexCache(input.StateDir, input.SourceID, input.TargetDir, signature, result.Index)
	}
	return result, nil
}

type soundCloudPlanStageInput struct {
	RemoteTracks   []soundCloudRemoteTrack
	State          soundCloudSyncState
	ArchiveKnownID idSet
	LocalIndex     map[string]int
	LocalFiles     []soundCloudLocalFile
	TargetDir      string
	Mode           SoundCloudMode
	AppendOnly     bool
}

type soundCloudPlanStageResult struct {
	Preflight    SoundCloudPreflight
	ArchiveGapID map[string]struct{}
	KnownGapID   map[string]struct{}
	PlannedID    map[string]struct{}
}

func planSoundCloudPreflightStage(input soundCloudPlanStageInput) soundCloudPlanStageResult {
	knownGapIDs := map[string]struct{}{}
	archiveGapIDs := map[string]struct{}{}
	availableLocalTitles := copyTitleCountMap(input.LocalIndex)
	localMatcher := newSoundCloudLocalMatcher(input.LocalFiles)

	knownCount := 0
	firstExisting := 0
	for i, track := range input.RemoteTracks {
		entry, knownFromState := input.State.ByID[track.ID]
		_, knownFromArchive := input.ArchiveKnownID[track.ID]
		if !knownFromState && !knownFromArchive {
			archiveGapIDs[track.ID] = struct{}{}
			continue
		}

		knownCount++
		if input.AppendOnly {
			if firstExisting == 0 {
				firstExisting = i + 1
			}
			continue
		}
		hasLocal := false
		if knownFromState {
			if stateEntryHasLocalFile(entry.FilePath, input.TargetDir) {
				hasLocal = true
			}
			if !hasLocal {
				if len(localMatcher.files) > 0 {
					hasLocal = localMatcher.consume(track.Title, track.ID)
				} else {
					hasLocal = consumeLocalTitleMatch(availableLocalTitles, track.Title)
				}
			}
		} else if len(localMatcher.files) > 0 {
			hasLocal = localMatcher.consume(track.Title, track.ID)
		} else if consumeLocalTitleMatch(availableLocalTitles, track.Title) {
			hasLocal = true
		}
		if hasLocal {
			if firstExisting == 0 {
				firstExisting = i + 1
			}
		} else {
			knownGapIDs[track.ID] = struct{}{}
		}
	}

	planned := map[string]struct{}{}
	switch input.Mode {
	case SoundCloudModeScanGaps:
		for id := range archiveGapIDs {
			planned[id] = struct{}{}
		}
		for id := range knownGapIDs {
			planned[id] = struct{}{}
		}
	default:
		limit := len(input.RemoteTracks)
		if firstExisting > 0 {
			limit = firstExisting - 1
		}
		for i := 0; i < limit; i++ {
			id := input.RemoteTracks[i].ID
			if _, gap := archiveGapIDs[id]; gap {
				planned[id] = struct{}{}
			}
			if _, knownGap := knownGapIDs[id]; knownGap {
				planned[id] = struct{}{}
			}
		}
	}

	return soundCloudPlanStageResult{
		Preflight: SoundCloudPreflight{
			RemoteTotal:          len(input.RemoteTracks),
			KnownCount:           knownCount,
			ArchiveGapCount:      len(archiveGapIDs),
			KnownGapCount:        len(knownGapIDs),
			FirstExistingIndex:   firstExisting,
			PlannedDownloadCount: len(planned),
			Mode:                 input.Mode,
		},
		ArchiveGapID: archiveGapIDs,
		KnownGapID:   knownGapIDs,
		PlannedID:    planned,
	}
}

func needsSoundCloudLocalIndex(remoteTracks []soundCloudRemoteTrack, state soundCloudSyncState, archiveKnownIDs idSet, targetDir string) bool {
	for _, track := range remoteTracks {
		entry, knownFromState := state.ByID[track.ID]
		_, knownFromArchive := archiveKnownIDs[track.ID]
		if knownFromArchive && !knownFromState {
			return true
		}
		// Preserve original behavior: when a state entry no longer points to an
		// existing file, we need the title index fallback to detect local matches.
		if knownFromState && !stateEntryHasLocalFile(entry.FilePath, targetDir) {
			return true
		}
	}
	return false
}
