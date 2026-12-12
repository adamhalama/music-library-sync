package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
)

func (stage downloadStage) publicationsDir() (string, error) {
	dir := filepath.Join(stage.dir, scdlPublicationsDir)
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("invalid SoundCloud publication journal")
	}
	return dir, nil
}

func (s *Syncer) resumeSCDLPublications(dir downloadStage, source config.Source, defaults config.Defaults) (bool, error) {
	journal, err := dir.publicationsDir()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if marker, err := os.Lstat(filepath.Join(journal, scdlPublicationComplete)); err == nil && marker.Mode().IsRegular() {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, errors.New("invalid SoundCloud publication completion marker")
	}
	baseline, err := readSCDLArchiveBaseline(dir)
	if err != nil {
		return false, err
	}
	statePath, archivePath, err := resolveSCDLStageStatePaths(source, defaults)
	if err != nil {
		return false, err
	}
	if statePath != baseline.StatePath || archivePath != baseline.ArchivePath {
		return false, errSCDLStageStateLocationChanged
	}
	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		return false, err
	}
	archive, err := parseSoundCloudArchive(archivePath)
	if err != nil {
		return false, err
	}
	stage := scdlDownloadStage{
		downloadStage: dir, statePath: statePath, archivePath: archivePath,
		beforeState: state, beforeArchive: archive,
	}
	return true, stage.finish(s, source.ID, &sourceRunOutcome{})
}

func (stage *scdlDownloadStage) publishTrack(id, rel string) (string, error) {
	journal := filepath.Join(stage.dir, scdlPublicationsDir, id)
	var suffix int
	info, err := os.Lstat(journal)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return "", errors.New("invalid SoundCloud publication record")
		}
		payload, err := os.ReadFile(journal)
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(payload, &suffix); err != nil || suffix < 0 {
			return "", errors.New("invalid SoundCloud publication record")
		}
		path, err := stage.linkStaged(rel, numberedSCDLPath(rel, suffix), nil)
		if !errors.Is(err, os.ErrExist) {
			return path, err
		}
		staged, stagedErr := os.Lstat(filepath.Join(stage.dir, rel))
		published, publishedErr := os.Lstat(path)
		if stagedErr == nil && publishedErr == nil && os.SameFile(staged, published) {
			return path, nil
		}
		return "", fmt.Errorf("SoundCloud publication destination changed: %s", path)
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}

	if old := stage.beforeState.ByID[id]; stateEntryHasLocalFile(old.FilePath, stage.target) {
		return "", nil
	}
	for suffix = 0; ; suffix++ {
		candidate := numberedSCDLPath(rel, suffix)
		path, err := stage.linkStaged(rel, candidate, func() error {
			if _, err := os.Lstat(filepath.Join(stage.target, candidate)); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return err
				}
				return os.ErrExist
			}
			return recordSCDLPublication(journal, suffix)
		})
		if !errors.Is(err, os.ErrExist) {
			return path, err
		}
		// If another writer won the hard-link race, try the next name.
		if path != "" {
			if err := os.Remove(journal); err != nil {
				return "", err
			}
		}
	}
}

func numberedSCDLPath(rel string, suffix int) string {
	if suffix == 0 {
		return rel
	}
	ext := filepath.Ext(rel)
	return fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(rel, ext), suffix, ext)
}

func recordSCDLPublication(path string, suffix int) error {
	file, err := os.CreateTemp(filepath.Dir(path), "pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encodeErr := json.NewEncoder(file).Encode(suffix)
	if err := errors.Join(encodeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
