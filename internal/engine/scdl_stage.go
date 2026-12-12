package engine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

// SCDLCompletedFile is yt-dlp's private record of files after postprocessing.
const SCDLCompletedFile = ".udl-scdl-completed"

const (
	scdlArchiveBaselineFile = ".udl-scdl-archive-baseline"
	scdlPrivateState        = ".udl-scdl-state"
	scdlPrivateArchive      = ".udl-scdl-archive"
	scdlRetainedStage       = ".udl-scdl-retained"
	scdlPublicationsDir     = ".udl-scdl-publications"
	scdlPublicationComplete = "complete"
	scdlStageCleanup        = ".udl-scdl-cleanup"
)

var scdlStageControls = []string{SCDLCompletedFile, scdlArchiveBaselineFile, scdlPrivateState, scdlPrivateArchive, scdlPrivateState + ".lock", scdlPublicationsDir, scdlRetainedStage, soundCloudSelectionMismatch, scdlStageCleanup}

var (
	errSCDLStageStateLocationChanged = errors.New("scdl state or archive location changed since the interrupted run")
	errSCDLCompletedOutsideStage     = errors.New("completed scdl path is outside the stage")
)

type scdlDownloadStage struct {
	downloadStage
	statePath     string
	archivePath   string
	beforeState   soundCloudSyncState
	beforeArchive idSet
	retain        bool
}

func openSCDLDownloadStage(source config.Source, defaults config.Defaults) (*scdlDownloadStage, error) {
	statePath, archivePath, err := resolveSCDLStageStatePaths(source, defaults)
	if err != nil {
		return nil, err
	}
	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		return nil, err
	}
	archive, err := parseSoundCloudArchive(archivePath)
	if err != nil {
		return nil, err
	}
	stage, err := openDownloadStage(source.TargetDir, source.ID)
	if err != nil {
		return nil, err
	}
	return &scdlDownloadStage{
		downloadStage: stage, statePath: statePath, archivePath: archivePath,
		beforeState: state, beforeArchive: archive,
	}, nil
}

func resolveSCDLStageStatePaths(source config.Source, defaults config.Defaults) (string, string, error) {
	statePath, err := config.ResolveStateFile(defaults.StateDir, source.StateFile)
	if err != nil {
		return "", "", err
	}
	statePath, err = filepath.Abs(statePath)
	if err != nil {
		return "", "", err
	}
	statePath, err = fileops.ResolveSymlinks(statePath)
	if err != nil {
		return "", "", err
	}
	archivePath := source.DownloadArchivePath
	if archivePath == "" {
		archivePath, err = resolveSoundCloudArchivePath(source, defaults)
		if err != nil {
			return "", "", err
		}
	}
	archivePath, err = filepath.Abs(archivePath)
	if err != nil {
		return "", "", err
	}
	archivePath, err = fileops.ResolveSymlinks(archivePath)
	if err != nil {
		return "", "", err
	}
	return statePath, archivePath, nil
}

type scdlArchiveBaseline struct {
	StatePath   string
	ArchivePath string
	KnownIDs    idSet
}

func (stage *scdlDownloadStage) saveArchiveBaseline() error {
	baseline := scdlArchiveBaseline{StatePath: stage.statePath, ArchivePath: stage.archivePath, KnownIDs: stage.beforeArchive}
	payload, err := json.Marshal(baseline)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage.dir, scdlArchiveBaselineFile), payload, 0o600)
}

func recoverSCDLDownloadStage(dir downloadStage, source config.Source, defaults config.Defaults) error {
	baseline, err := readSCDLArchiveBaseline(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	statePath, archivePath, err := resolveSCDLStageStatePaths(source, defaults)
	if err != nil {
		return err
	}
	if statePath != baseline.StatePath || archivePath != baseline.ArchivePath {
		return errSCDLStageStateLocationChanged
	}

	stage := scdlDownloadStage{downloadStage: dir, statePath: statePath, archivePath: archivePath, beforeArchive: baseline.KnownIDs}
	return stage.discardPendingRecords()
}

func readSCDLArchiveBaseline(dir downloadStage) (scdlArchiveBaseline, error) {
	var baseline scdlArchiveBaseline
	path := filepath.Join(dir.dir, scdlArchiveBaselineFile)
	info, err := os.Lstat(path)
	if err != nil {
		return baseline, err
	}
	if !info.Mode().IsRegular() {
		return baseline, fmt.Errorf("scdl archive baseline is not a regular file")
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return baseline, err
	}
	err = json.Unmarshal(payload, &baseline)
	return baseline, err
}

func (stage *scdlDownloadStage) discardPendingRecords() error {
	state, err := parseSoundCloudSyncState(stage.statePath)
	if err != nil {
		return err
	}
	completed, err := stage.completedFiles()
	if err != nil {
		return err
	}
	discard := idSet{}
	for _, entry := range completed {
		if !stateEntryHasLocalFile(state.ByID[entry.ID].FilePath, stage.target) {
			discard[entry.ID] = struct{}{}
		}
	}
	var lines []string
	stagedRows := false
	for _, entry := range state.Entries {
		path := entry.FilePath
		if path != "" && !filepath.IsAbs(path) {
			path = filepath.Join(stage.target, path)
		}
		rel, err := filepath.Rel(stage.dir, path)
		if err == nil && filepath.IsLocal(rel) {
			discard[entry.ID] = struct{}{}
			stagedRows = true
			continue
		}
		lines = append(lines, entry.RawLine)
	}
	// Remove pending archive records first. The staged rows remain as evidence
	// if the process is interrupted again before the state update.
	if err := stage.filterArchive(func(id string) bool {
		_, remove := discard[id]
		return !remove
	}); err != nil {
		return err
	}
	if stagedRows {
		return writeSoundCloudLinesAtomically(stage.statePath, ".udl-sync-stage-*.scdl", lines)
	}
	return nil
}

// prepare gives scdl no paths to existing media. Its private archive still
// supports skipping and breaking on existing tracks, including older state-only rows.
func (stage *scdlDownloadStage) prepare(repairIDs idSet) error {
	if err := os.WriteFile(filepath.Join(stage.dir, scdlPrivateState), nil, 0o600); err != nil {
		return err
	}
	known := idSet{}
	for id := range stage.beforeArchive {
		known[id] = struct{}{}
	}
	for id, entry := range stage.beforeState.ByID {
		if stateEntryHasLocalFile(entry.FilePath, stage.target) {
			known[id] = struct{}{}
		}
	}
	var ids []string
	for id := range known {
		if _, repair := repairIDs[id]; !repair {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var archive strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&archive, "soundcloud %s\n", id)
	}
	return os.WriteFile(filepath.Join(stage.dir, scdlPrivateArchive), []byte(archive.String()), 0o600)
}

func (stage *scdlDownloadStage) finish(s *Syncer, sourceID string, outcome *sourceRunOutcome) error {
	completed, err := stage.completedFiles()
	if err == nil {
		err = stage.publishCompleted(s, sourceID, completed, outcome)
	}
	if err == nil || errors.Is(err, errSCDLCompletedOutsideStage) {
		return err
	}
	stage.retain = true
	markerErr := os.WriteFile(filepath.Join(stage.dir, scdlRetainedStage), nil, 0o600)
	return errors.Join(fmt.Errorf("kept SoundCloud staging directory %s: %w", stage.dir, err), markerErr)
}

type scdlCompleted struct {
	ID   string
	Path string
}

func (stage *scdlDownloadStage) hasCompletionRecords() bool {
	if stage == nil {
		return false
	}
	info, err := os.Lstat(filepath.Join(stage.dir, SCDLCompletedFile))
	// Let finalization diagnose an unreadable or malformed report.
	return !errors.Is(err, os.ErrNotExist) && (err != nil || !info.Mode().IsRegular() || info.Size() > 0)
}

func (stage *scdlDownloadStage) completedFiles() ([]scdlCompleted, error) {
	path := filepath.Join(stage.dir, SCDLCompletedFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("scdl completion record is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var completed []scdlCompleted
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		id, path, ok := strings.Cut(scanner.Text(), "\t")
		var entry scdlCompleted
		if !ok || json.Unmarshal([]byte(id), &entry.ID) != nil || json.Unmarshal([]byte(path), &entry.Path) != nil ||
			entry.ID == "" || strings.Trim(entry.ID, "0123456789") != "" {
			return nil, fmt.Errorf("invalid scdl completion record")
		}
		completed = append(completed, entry)
	}
	return completed, scanner.Err()
}

func (stage *scdlDownloadStage) publishCompleted(s *Syncer, sourceID string, completed []scdlCompleted, outcome *sourceRunOutcome) error {
	files, err := stage.stagedFiles()
	if err != nil {
		return err
	}
	byPath := map[string]string{}
	var orderedPaths []string
	seenIDs := idSet{}
	outsidePaths := map[string]bool{}
	outsideIDs := idSet{}
	var outsideErr error
	for _, entry := range completed {
		path := entry.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(stage.target, path)
		}
		rel, relErr := filepath.Rel(stage.dir, path)
		resolved, err := fileops.ResolveSymlinks(path)
		resolvedRel, resolvedErr := filepath.Rel(stage.dir, resolved)
		if err != nil {
			return fmt.Errorf("resolve completed scdl path %q: %w", entry.Path, err)
		}
		if resolvedErr != nil || !filepath.IsLocal(resolvedRel) {
			outsidePaths[rel] = true
			outsideIDs[entry.ID] = struct{}{}
			outsideErr = errors.Join(outsideErr, fmt.Errorf("%w: %q", errSCDLCompletedOutsideStage, entry.Path))
			continue
		}
		if relErr != nil || !validStagePath(rel) || hasParentTraversal(entry.Path) {
			s.stageWarning(sourceID, fmt.Errorf("invalid completed scdl path %q", entry.Path))
			continue
		}
		if slices.Contains(scdlStageControls, rel) {
			return fmt.Errorf("completion record references a SoundCloud staging control file")
		}
		if isIncompleteStageFile(rel) || fileops.IsInStagingDir(rel) {
			continue
		}
		if _, err := stage.regularPath(rel); err != nil {
			return fmt.Errorf("validate completed SoundCloud track %s: %w", entry.ID, err)
		}
		if id, seen := byPath[rel]; seen {
			if id != entry.ID {
				return fmt.Errorf("multiple SoundCloud tracks downloaded as %s", rel)
			}
			continue
		}
		if _, seen := seenIDs[entry.ID]; seen {
			return fmt.Errorf("track %s has multiple staged files", entry.ID)
		}
		seenIDs[entry.ID] = struct{}{}
		byPath[rel] = entry.ID
		orderedPaths = append(orderedPaths, rel)
	}

	// Validate the full stage before publishing the first file.
	for _, rel := range files {
		if outsidePaths[rel] {
			continue
		}
		if byPath[rel] == "" && !isDownloadSidecar(rel) {
			return fmt.Errorf("staged file has no completion record: %s", rel)
		}
		if _, err := stage.regularPath(rel); err != nil {
			return err
		}
	}
	if len(orderedPaths) > 0 {
		if _, err := stage.publicationsDir(); errors.Is(err, os.ErrNotExist) {
			if err := stage.saveArchiveBaseline(); err != nil {
				return err
			}
			if err := os.Mkdir(filepath.Join(stage.dir, scdlPublicationsDir), 0o700); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	var stateRecords, archiveRecords []string
	replacedStateRows := map[string]string{}
	var publicationErr error
	for _, rel := range orderedPaths {
		id := byPath[rel]
		if _, outside := outsideIDs[id]; outside {
			continue
		}
		path, err := stage.publishTrack(id, rel)
		if err != nil {
			publicationErr = err
			break
		}
		if path == "" {
			continue
		}
		if name, published := filepath.Base(rel), filepath.Base(path); name != published {
			outcome.RenamedOnClash = append(outcome.RenamedOnClash, SoundCloudRenamedDownload{
				OriginalName: name, PublishedName: published, SourceID: sourceID, TrackID: id,
			})
		}
		row := fmt.Sprintf("soundcloud %s %s", id, path)
		if old, exists := stage.beforeState.ByID[id]; exists {
			if old.RawLine != row {
				replacedStateRows[old.RawLine] = row
			}
		} else {
			stateRecords = append(stateRecords, row)
		}
		if _, known := stage.beforeArchive[id]; !known {
			archiveRecords = append(archiveRecords, "soundcloud "+id)
		}
	}
	if err := writeSCDLRecords(stage.statePath, stateRecords, replacedStateRows); err != nil {
		return errors.Join(publicationErr, err)
	}
	if err := writeSCDLRecords(stage.archivePath, archiveRecords, nil); err != nil {
		return errors.Join(publicationErr, err)
	}
	if publicationErr != nil {
		return publicationErr
	}
	if len(orderedPaths) > 0 {
		// Once both live files commit, switch atomically from replay to cleanup.
		// Keep this root marker until every other stage entry is gone.
		marker := filepath.Join(stage.dir, scdlStageCleanup)
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			return err
		}
		for _, rel := range orderedPaths {
			_ = os.Remove(filepath.Join(stage.dir, rel))
		}
	}
	for _, rel := range files {
		if byPath[rel] == "" && !outsidePaths[rel] {
			if _, err := stage.publish(rel, rel); err != nil {
				s.stageWarning(sourceID, err)
			}
		}
	}
	return outsideErr
}

func (stage *scdlDownloadStage) filterArchive(keep func(string) bool) error {
	payload, err := os.ReadFile(stage.archivePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var retained bytes.Buffer
	for _, line := range bytes.SplitAfter(payload, []byte("\n")) {
		id := parseSoundCloudArchiveLineID(string(line))
		_, known := stage.beforeArchive[id]
		if id == "" || known || keep(id) {
			retained.Write(line)
		}
	}
	if bytes.Equal(payload, retained.Bytes()) {
		return nil
	}

	info, err := os.Stat(stage.archivePath)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(stage.archivePath), ".udl-archive-stage-*.txt")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := temp.Chmod(info.Mode().Perm()); err != nil {
		_ = temp.Close()
		return err
	}
	_, writeErr := temp.Write(retained.Bytes())
	if err := errors.Join(writeErr, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	return fileops.ReplaceFileSafely(temp.Name(), stage.archivePath)
}
