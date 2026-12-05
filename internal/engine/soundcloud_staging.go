package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
	"github.com/jaa/update-downloads/internal/output"
)

type soundCloudStagingEmitter struct {
	output.EventEmitter
	finished *output.Event
}

func (e *soundCloudStagingEmitter) Emit(event output.Event) error {
	if event.Event == output.EventSourceFinished {
		e.finished = &event
		return nil
	}
	return e.EventEmitter.Emit(event)
}

func makeSoundCloudStage(target, pattern string) (string, error) {
	target, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(target, pattern)
	if err != nil {
		return "", err
	}
	downloads := filepath.Join(stage, "downloads")
	if err := os.Mkdir(downloads, 0o700); err != nil {
		_ = os.RemoveAll(stage)
		return "", err
	}
	return downloads, nil
}

var errSoundCloudStageExists = errors.New("SoundCloud staging directory already exists")

func managedSoundCloudStagePath(stateDir, sourceID string) (string, error) {
	stateDir, err := config.ExpandPath(stateDir)
	if err != nil {
		return "", err
	}
	stage, err := filepath.Abs(filepath.Join(stateDir, ".udl-scdl-"+sourceID))
	if err != nil {
		return "", err
	}
	parent, err := fileops.ResolveSymlinks(filepath.Dir(stage))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(stage)), nil
}

func soundCloudStageExistsError(stage string) error {
	return fmt.Errorf("%w at %q; if no sync is active, move or delete the retained files and remove the staging directory, then run sync again", errSoundCloudStageExists, stage)
}

func checkManagedSoundCloudStage(cfg config.Config, source config.Source) error {
	stage, err := managedSoundCloudStagePath(cfg.Defaults.StateDir, source.ID)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(stage); err == nil {
		return soundCloudStageExistsError(stage)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	for _, other := range cfg.Sources {
		target, err := config.ResolveTargetDir(other.TargetDir)
		if err != nil {
			return fmt.Errorf("resolve target for %s: %w", other.ID, err)
		}
		target, err = filepath.Abs(target)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(target, stage)
		inside := err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
		if !inside {
			// Compare directory identity as well for case-insensitive filesystems.
			targetInfo, err := os.Stat(target)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			for parent := filepath.Dir(stage); targetInfo != nil; parent = filepath.Dir(parent) {
				if info, err := os.Stat(parent); err == nil && os.SameFile(info, targetInfo) {
					inside = true
					break
				}
				if parent == filepath.Dir(parent) {
					break
				}
			}
		}
		if inside {
			return fmt.Errorf("SoundCloud staging directory %q is inside source %q target %q; set state_dir outside source targets", stage, other.ID, target)
		}
	}
	return nil
}

func makeManagedSoundCloudStage(stage string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(stage), 0o700); err != nil {
		return "", err
	}
	// Creating the directory also reserves it against another sync process.
	if err := os.Mkdir(stage, 0o700); errors.Is(err, os.ErrExist) {
		return "", soundCloudStageExistsError(stage)
	} else if err != nil {
		return "", err
	}
	downloads := filepath.Join(stage, "downloads")
	if err := os.Mkdir(downloads, 0o700); err != nil {
		_ = os.Remove(stage)
		return "", err
	}
	return downloads, nil
}

func stagedSoundCloudFile(stage, path string) (string, string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(stage, path)
	}
	path = filepath.Clean(path)
	relative, err := filepath.Rel(stage, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("downloaded path is outside the staging directory")
	}
	if err := checkSoundCloudDirectories(stage, filepath.Dir(relative), false); err != nil {
		return "", "", err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && filepath.Ext(path) == ".aac" {
		// scdl records the download filename before yt-dlp remuxes AAC to M4A.
		path = strings.TrimSuffix(path, ".aac") + ".m4a"
		relative = strings.TrimSuffix(relative, ".aac") + ".m4a"
		info, err = os.Lstat(path)
	}
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("downloaded path is not a regular file")
	}
	return path, relative, nil
}

func soundCloudPublishPath(target, relative string) (string, error) {
	if strings.ContainsAny(relative, "\r\n") || strings.ContainsAny(target, "\r\n") {
		return "", fmt.Errorf("published path contains a newline")
	}
	if err := checkSoundCloudDirectories(target, filepath.Dir(relative), true); err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(target, relative))
}

func checkSoundCloudDirectories(root, relative string, create bool) error {
	if relative == "." {
		return nil
	}
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		root = filepath.Join(root, component)
		if create {
			if err := os.Mkdir(root, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		info, err := os.Lstat(root)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("expected a directory without symlinks: %s", root)
		}
	}
	return nil
}

func linkSoundCloudFile(source, target string) error {
	// Both paths are on the target filesystem. Link fails atomically if any
	// file already occupies the destination and cleanup unlinks the staged name.
	if err := os.Link(source, target); err != nil {
		return fmt.Errorf("cannot add %s without overwriting: %w", target, err)
	}
	return nil
}

func publishStagedSoundCloudFile(source, target string) error {
	err := linkSoundCloudFile(source, target)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	// State and the library can be on different filesystems. Copy into a
	// private directory on the destination filesystem, then publish atomically.
	temp, err := os.MkdirTemp(filepath.Dir(target), ".udl-publish-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	copyPath := filepath.Join(temp, "download")
	if err := copyDownloadExclusively(source, copyPath); err != nil {
		return err
	}
	return linkSoundCloudFile(copyPath, target)
}

func (s *Syncer) publishSoundCloudDownloads(sourceID, stage, target string, swap soundCloudStateSwap) (map[string]string, error) {
	state, err := parseSoundCloudSyncState(swap.TempSyncPath)
	if err != nil {
		return nil, err
	}
	type stagedDownload struct {
		id, path, destination string
	}
	var downloads []stagedDownload
	for _, entry := range state.Entries {
		if entry.ID == "" {
			continue
		}
		path, relative, err := stagedSoundCloudFile(stage, entry.FilePath)
		if err != nil {
			return nil, err
		}
		destination, err := soundCloudPublishPath(target, relative)
		if err != nil {
			return nil, err
		}
		downloads = append(downloads, stagedDownload{entry.ID, path, destination})
	}

	var syncLines, archiveLines []string
	paths := map[string]string{}
	var linkErr error
	for _, download := range downloads {
		destination := paths[download.path]
		if destination == "" {
			original := download.destination
			destination = original
			ext := filepath.Ext(original)
			stem := strings.TrimSuffix(original, ext)
			for i := 1; ; i++ {
				linkErr = publishStagedSoundCloudFile(download.path, destination)
				if !errors.Is(linkErr, os.ErrExist) {
					break
				}
				destination = fmt.Sprintf("%s (%d)%s", stem, i, ext)
			}
			if linkErr != nil {
				break
			}
			if destination != original {
				_ = s.Emitter.Emit(output.Event{Timestamp: s.Now(), Level: output.LevelWarn, Event: output.EventSourcePreflight,
					SourceID: sourceID, Message: fmt.Sprintf("[%s] kept %q (already exists), added %q", sourceID, original, destination)})
			}
			paths[download.path] = destination
		}
		syncLines = append(syncLines, fmt.Sprintf("soundcloud %s %s", download.id, destination))
		archiveLines = append(archiveLines, "soundcloud "+download.id)
	}
	if len(syncLines) == 0 {
		return nil, linkErr
	}
	if err := os.WriteFile(swap.TempSyncPath, []byte(strings.Join(syncLines, "\n")+"\n"), 0o600); err != nil {
		return nil, errors.Join(linkErr, err)
	}
	// scdl may have archived files whose links failed. Commit only published IDs.
	if err := os.WriteFile(swap.TempArchivePath, []byte(strings.Join(archiveLines, "\n")+"\n"), 0o600); err != nil {
		return nil, errors.Join(linkErr, err)
	}
	if err := commitTempStateFiles(swap); err != nil {
		return nil, errors.Join(linkErr, err)
	}
	return paths, linkErr
}

func cleanupSoundCloudStage(stage string, recorded map[string]string) error {
	err := filepath.WalkDir(stage, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// A custom scdl filename template can omit the audio extension.
		if !entry.IsDir() && recorded[path] == "" {
			return fmt.Errorf("unpublished or unrecorded download %q", path)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("kept SoundCloud staging directory %q: %w", filepath.Dir(stage), err)
	}
	return os.RemoveAll(filepath.Dir(stage))
}
