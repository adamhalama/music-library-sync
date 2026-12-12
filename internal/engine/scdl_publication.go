package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	cleanup := filepath.Join(dir.dir, scdlStageCleanup)
	if marker, err := os.Lstat(cleanup); err == nil && marker.Mode().IsRegular() {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, errors.New("invalid SoundCloud staging cleanup marker")
	}
	if err := dir.checkSelectionMismatch(); err != nil {
		// A rejected selection never reaches publication. Discard its private
		// files without attempting to replay or recover any live records.
		if errors.Is(err, errSoundCloudSelectionMismatch) {
			return true, nil
		}
		return false, err
	}
	journal, err := dir.publicationsDir()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	legacyComplete := filepath.Join(journal, scdlPublicationComplete)
	if marker, err := os.Lstat(legacyComplete); err == nil && marker.Mode().IsRegular() {
		return true, os.Rename(legacyComplete, cleanup)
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

type scdlPublication struct {
	Staged   string
	Suffix   int
	Size     int64
	Modified time.Time
}

func (stage *scdlDownloadStage) publishTrack(id, rel string) (string, error) {
	journal := filepath.Join(stage.dir, scdlPublicationsDir, id)
	stagedPath, err := stage.regularPath(rel)
	if err != nil {
		return "", err
	}
	staged, err := os.Stat(stagedPath)
	if err != nil {
		return "", err
	}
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
		var publication scdlPublication
		if err := json.Unmarshal(payload, &publication); err != nil || publication.Staged != rel || publication.Suffix < 0 {
			return "", errors.New("invalid SoundCloud publication record")
		}
		if publication.Size != staged.Size() || !publication.Modified.Equal(staged.ModTime()) {
			return "", fmt.Errorf("SoundCloud staged file changed after publication started: %s", stagedPath)
		}
		path, err := stage.linkStaged(rel, numberedSCDLPath(rel, publication.Suffix), nil)
		if !errors.Is(err, os.ErrExist) {
			return path, err
		}
		published, publishedErr := os.Lstat(path)
		if publishedErr == nil && os.SameFile(staged, published) {
			return path, nil
		}
		return "", fmt.Errorf("SoundCloud publication destination changed: %s", path)
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}

	if old := stage.beforeState.ByID[id]; stateEntryHasLocalFile(old.FilePath, stage.target) {
		return "", nil
	}
	for suffix := 0; ; suffix++ {
		candidate := numberedSCDLPath(rel, suffix)
		path, err := stage.linkStaged(rel, candidate, func() error {
			if _, err := os.Lstat(filepath.Join(stage.target, candidate)); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return err
				}
				return os.ErrExist
			}
			return recordSCDLPublication(journal, scdlPublication{rel, suffix, staged.Size(), staged.ModTime()})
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

func recordSCDLPublication(path string, publication scdlPublication) error {
	file, err := os.CreateTemp(filepath.Dir(path), "pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encodeErr := json.NewEncoder(file).Encode(publication)
	if err := errors.Join(encodeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// Each state or archive update commits in one rename, so recovery sees a
// complete record or the original file, including after a short write.
func writeSCDLRecords(path string, records []string, replacedRows map[string]string) error {
	if len(records) == 0 && len(replacedRows) == 0 {
		return nil
	}
	mode := os.FileMode(0o644)
	var payload []byte
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode().IsRegular():
		mode = info.Mode().Perm()
		payload, err = os.ReadFile(path)
		if err != nil {
			return err
		}
	case err == nil:
		return fmt.Errorf("SoundCloud state or archive path is not a regular file: %s", path)
	case !errors.Is(err, os.ErrNotExist) || len(replacedRows) != 0:
		return err
	}
	if len(replacedRows) > 0 {
		updated := replaceSoundCloudLines(payload, replacedRows)
		if bytes.Equal(updated, payload) {
			return errors.New("SoundCloud state changed before its staged record could be committed")
		}
		payload = updated
	}
	if len(records) > 0 {
		if len(payload) > 0 && payload[len(payload)-1] != '\n' {
			payload = append(payload, '\n')
		}
		payload = append(payload, strings.Join(records, "\n")+"\n"...)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".udl-scdl-record-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(payload)
	if err := errors.Join(writeErr, file.Chmod(mode), file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
