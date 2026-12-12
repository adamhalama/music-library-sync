package engine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

// SCDLCompletedFile is yt-dlp's private record of files after postprocessing.
const SCDLCompletedFile = ".udl-scdl-completed"

const scdlArchiveBaselineFile = ".udl-scdl-archive-baseline"

var (
	errSCDLStageStateLocationChanged = errors.New("scdl state or archive location changed since the interrupted run")
	errSCDLCompletedOutsideStage     = errors.New("completed scdl path is outside the stage")
	errSCDLPublishMedia              = errors.New("failed to publish completed scdl media")
)

type scdlDownloadStage struct {
	downloadStage
	statePath     string
	archivePath   string
	beforeState   soundCloudSyncState
	beforeArchive idSet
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
	statePath, err := resolveStageStatePath(source, defaults)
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
	path := filepath.Join(dir.dir, scdlArchiveBaselineFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("scdl archive baseline is not a regular file")
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var baseline scdlArchiveBaseline
	if err := json.Unmarshal(payload, &baseline); err != nil {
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

// finish reconciles the downloader's live state and archive without restoring
// rows that scdl removed for vanished tracks.
func (stage *scdlDownloadStage) finish(s *Syncer, sourceID string, publish bool) (publishErr, reconcileErr error) {
	if stage == nil {
		return nil, nil
	}
	state, err := parseSoundCloudSyncState(stage.statePath)
	if err != nil {
		return nil, err
	}
	var completed []scdlCompleted
	publishedIDs := map[string]string{}
	if publish {
		completed, publishErr = stage.completedFiles()
		if publishErr == nil {
			publishedIDs, publishErr = stage.publishCompleted(s, sourceID, completed)
		}
	}

	var lines []string
	changed := false
	recorded := idSet{}
	for _, entry := range state.Entries {
		if _, ok := publishedIDs[entry.ID]; ok {
			changed = true
			continue
		}
		if entry.ID != "" && entry.RawLine != stage.beforeState.ByID[entry.ID].RawLine {
			changed = true
			if publish {
				s.stageWarning(sourceID, fmt.Errorf("skipping state for SoundCloud track %s because %s was not published", entry.ID, entry.FilePath))
			}
			continue
		}
		lines = append(lines, entry.RawLine)
		recorded[entry.ID] = struct{}{}
	}
	// scdl may stop at an existing track before it has written any sync rows.
	// Keep the completed downloads in the order reported by yt-dlp.
	for _, entry := range completed {
		if final := publishedIDs[entry.ID]; final != "" {
			if _, duplicate := recorded[entry.ID]; !duplicate {
				lines = append(lines, fmt.Sprintf("soundcloud %s %s", entry.ID, final))
				recorded[entry.ID] = struct{}{}
				changed = true
			}
		}
	}
	var stateErr error
	if changed {
		stateErr = writeSoundCloudLinesAtomically(stage.statePath, ".udl-sync-stage-*.scdl", lines)
	}
	if stateErr != nil {
		publishedIDs = nil
	}
	return publishErr, errors.Join(stateErr, stage.filterArchive(func(id string) bool {
		return publishedIDs[id] != ""
	}))
}

type scdlCompleted struct {
	ID   string
	Path string
}

func (stage *scdlDownloadStage) hasCompletionRecords() bool {
	if stage == nil {
		return false
	}
	completed, err := stage.completedFiles()
	return err == nil && len(completed) > 0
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

func (stage *scdlDownloadStage) publishCompleted(s *Syncer, sourceID string, completed []scdlCompleted) (map[string]string, error) {
	files, err := stage.stagedFiles()
	if err != nil {
		return nil, err
	}
	resolvedStage, err := fileops.ResolveSymlinks(stage.dir)
	if err != nil {
		return nil, err
	}
	byPath := map[string]string{}
	outsideIDs := idSet{}
	var publishErr error
	for _, entry := range completed {
		path := entry.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(stage.target, path)
		}
		resolvedPath, resolveErr := fileops.ResolveSymlinks(path)
		if resolveErr != nil {
			outsideIDs[entry.ID] = struct{}{}
			publishErr = errors.Join(publishErr, fmt.Errorf("resolve completed scdl path %q: %w", entry.Path, resolveErr))
			continue
		}
		rel, err := filepath.Rel(resolvedStage, resolvedPath)
		if err != nil || !filepath.IsLocal(rel) {
			outsideIDs[entry.ID] = struct{}{}
			publishErr = errors.Join(publishErr, fmt.Errorf("%w: %q", errSCDLCompletedOutsideStage, entry.Path))
			continue
		}
		if !validStagePath(rel) || hasParentTraversal(entry.Path) {
			s.stageWarning(sourceID, fmt.Errorf("invalid completed scdl path %q", entry.Path))
			continue
		}
		if id, seen := byPath[rel]; seen && id != entry.ID {
			// More than one track resolved to this name within the same invocation.
			s.stageWarning(sourceID, fmt.Errorf("multiple SoundCloud tracks downloaded as %s", rel))
			byPath[rel] = ""
		} else {
			byPath[rel] = entry.ID
		}
	}

	published := map[string]string{}
	for _, rel := range files {
		id := byPath[rel]
		if _, outside := outsideIDs[id]; outside {
			continue
		}
		if id == "" && !isDownloadSidecar(rel) {
			s.stageWarning(sourceID, fmt.Errorf("skipping staged file without a completion record: %s", rel))
			continue
		}
		path, err := stage.publish(rel, rel)
		if err != nil {
			if id != "" && !errors.Is(err, os.ErrExist) {
				publishErr = errors.Join(publishErr, fmt.Errorf("%w %q: %w", errSCDLPublishMedia, rel, err))
				continue
			}
			s.stageWarning(sourceID, err)
			continue
		}
		if id != "" {
			published[id] = path
		}
	}
	return published, publishErr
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
