package engine

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
	"github.com/jaa/update-downloads/internal/output"
)

type downloadStage struct {
	dir    string
	target string
}

func stagePrefix(id string) string {
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, id)
	if safe != id || len(safe) > 80 {
		hash := sha256.Sum256([]byte(id))
		safe = fmt.Sprintf("%.60s~%x", safe, hash[:8])
	}
	return ".udl-stage-" + safe + "-"
}

// Lock and recover a stage using the same state file, even through a symlink.
func resolveStageStatePath(source config.Source, defaults config.Defaults) (string, error) {
	path, err := config.ResolveStateFile(defaults.StateDir, source.StateFile)
	if err != nil {
		return "", err
	}
	// scdl publishes to the link target and must share the receiver's lock
	// before it exists. Spotify's first atomic rename replaces a dangling link.
	if source.Adapter.Kind == "scdl" {
		return fileops.ResolveRecordPath(path)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return fileops.ResolveSymlinks(path)
}

func resolveDownloadTarget(target string) (string, error) {
	target, err := config.ResolveTargetDir(target)
	if err != nil {
		return "", err
	}
	return filepath.Abs(target)
}

func openDownloadStage(target, sourceID string) (downloadStage, error) {
	target, err := resolveDownloadTarget(target)
	if err != nil {
		return downloadStage{}, err
	}
	dir, err := os.MkdirTemp(target, stagePrefix(sourceID))
	if err != nil {
		return downloadStage{}, fmt.Errorf("create download staging directory: %w", err)
	}
	return downloadStage{dir: dir, target: target}, nil
}

func (s *Syncer) cleanupDownloadStage(sourceID string, stage downloadStage, rootControlFiles ...string) {
	if err := s.discardDownloadStage(sourceID, stage.dir, rootControlFiles...); err != nil {
		s.stageWarning(sourceID, fmt.Errorf("remove staging directory %s: %w", stage.dir, err))
	}
}

func (s *Syncer) discardDownloadStage(sourceID, dir string, rootControlFiles ...string) error {
	// Published files have already been unlinked from the stage.
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if filepath.Dir(path) == dir && slices.Contains(rootControlFiles, d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			s.stageWarning(sourceID, fmt.Errorf("discarding staged file %q", path))
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.stageWarning(sourceID, fmt.Errorf("inspect staging directory %s before removal: %w", dir, err))
	}
	if slices.Contains(rootControlFiles, scdlStageCleanup) {
		for _, marker := range []string{scdlStageCleanup, soundCloudSelectionMismatch} {
			if _, err := os.Lstat(filepath.Join(dir, marker)); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return err
				}
				return discardSCDLStageWithMarker(dir, marker)
			}
		}
	}
	return os.RemoveAll(dir)
}

func discardSCDLStageWithMarker(dir, marker string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != marker {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	// A crash can now leave only the marker or an empty stage.
	if err := os.Remove(filepath.Join(dir, marker)); err != nil {
		return err
	}
	return os.Remove(dir)
}

func (s *Syncer) stageWarning(sourceID string, err error) {
	_ = s.Emitter.Emit(output.Event{
		Timestamp: s.Now(), Level: output.LevelWarn, Event: output.EventSourcePreflight,
		SourceID: sourceID, Message: fmt.Sprintf("[%s] %v", sourceID, err),
	})
}

func (s *Syncer) recoverDownloadStages(defaults config.Defaults, source config.Source, remove bool) error {
	target, err := resolveDownloadTarget(source.TargetDir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	prefix := stagePrefix(source.ID)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		legacy := strings.HasPrefix(name, ".udl-append-")
		// MkdirTemp adds a decimal suffix. A source ID may share our prefix.
		_, suffixErr := strconv.ParseUint(strings.TrimPrefix(name, prefix), 10, 32)
		if !legacy && (!strings.HasPrefix(name, prefix) || suffixErr != nil) {
			continue
		}
		path := filepath.Join(target, name)
		count := 0
		err := filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				count++
			}
			return err
		})
		if err != nil {
			return fmt.Errorf("inspect leftover staging directory %s: %w", path, err)
		}
		if legacy || !remove {
			s.stageWarning(source.ID, fmt.Errorf("leftover staging directory %s contains %d file(s)", path, count))
			continue
		}
		var rootControlFiles []string
		switch {
		case source.Adapter.Kind == "scdl" && source.Sync.AppendOnly:
			rootControlFiles = []string{appendOnlyStageSyncFile, appendOnlyStageArchiveFile}
		case source.Adapter.Kind == "scdl":
			rootControlFiles = scdlStageControls
			stage := downloadStage{dir: path, target: target}
			resumed, err := s.resumeSCDLPublications(stage, source, defaults)
			if err != nil {
				return fmt.Errorf("resume SoundCloud publication in %s: %w", path, err)
			}
			if resumed {
				s.cleanupDownloadStage(source.ID, stage, rootControlFiles...)
				continue
			}
			if _, err := os.Lstat(filepath.Join(path, scdlRetainedStage)); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return err
				}
				return fmt.Errorf("retained SoundCloud staging directory %s: move or delete the retained files before retrying", path)
			}
			if err := recoverSCDLDownloadStage(stage, source, defaults); err != nil {
				recoveryErr := fmt.Errorf("recover state for leftover stage %s: %w", path, err)
				if !errors.Is(err, errSCDLStageStateLocationChanged) {
					return recoveryErr
				}
				s.stageWarning(source.ID, recoveryErr)
			}
		}
		s.stageWarning(source.ID, fmt.Errorf("removing leftover staging directory %s containing %d file(s)", path, count))
		if err := s.discardDownloadStage(source.ID, path, rootControlFiles...); err != nil {
			return err
		}
	}
	return nil
}

func isIncompleteStageFile(name string) bool {
	name = strings.ToLower(name)
	switch filepath.Ext(name) {
	case ".part", ".ytdl", ".crdownload":
		return true
	}
	// yt-dlp names its individual fragments with a numeric suffix.
	const fragment = ".part-frag"
	if i := strings.LastIndex(name, fragment); i >= 0 {
		number := name[i+len(fragment):]
		return number != "" && strings.Trim(number, "0123456789") == ""
	}
	return false
}

func hasParentTraversal(path string) bool {
	for _, name := range strings.Split(filepath.ToSlash(path), "/") {
		if name == ".." {
			return true
		}
	}
	return false
}

func isDownloadSidecar(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".avif", ".bmp", ".gif", ".jpeg", ".jpg", ".png", ".webp",
		".ass", ".description", ".json", ".lrc", ".nfo", ".srt", ".ssa", ".ttml", ".txt", ".vtt",
		".srv1", ".srv2", ".srv3":
		return true
	}
	return false
}

func validStagePath(rel string) bool {
	if !filepath.IsLocal(rel) || filepath.Clean(rel) == "." || strings.ContainsFunc(rel, unicode.IsControl) {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, name := range parts {
		if name == "" || name == ".." || i < len(parts)-1 && fileops.IsStagingDirName(name) {
			return false
		}
	}
	return true
}

func (stage downloadStage) regularPath(rel string) (string, error) {
	if !validStagePath(rel) {
		return "", fmt.Errorf("unsafe staged path %q", rel)
	}
	info, err := os.Lstat(stage.dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("staging root %s is not a real directory", stage.dir)
	}
	path := stage.dir
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	for i, name := range parts {
		path = filepath.Join(path, name)
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if i < len(parts)-1 && !info.IsDir() || i == len(parts)-1 && !info.Mode().IsRegular() {
			return "", fmt.Errorf("staged path %q has a symlink or non-regular component", rel)
		}
	}
	return path, nil
}

func (stage downloadStage) publish(srcRel, destRel string) (string, error) {
	dest, err := stage.linkStaged(srcRel, destRel, nil)
	if err != nil {
		return "", err
	}
	// Cleanup also removes the staged name if unlinking it here fails.
	_ = os.Remove(filepath.Join(stage.dir, srcRel))
	return dest, nil
}

func (stage downloadStage) linkStaged(srcRel, destRel string, beforeLink func() error) (string, error) {
	src, err := stage.regularPath(srcRel)
	if err != nil {
		return "", err
	}
	if !validStagePath(destRel) {
		return "", fmt.Errorf("unsafe destination path %q", destRel)
	}
	dir := stage.target
	if parent := filepath.Dir(destRel); parent != "." {
		for _, name := range strings.Split(parent, string(filepath.Separator)) {
			dir = filepath.Join(dir, name)
			if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return "", err
			}
			info, err := os.Lstat(dir)
			if err != nil {
				return "", err
			}
			if !info.IsDir() {
				return "", fmt.Errorf("destination parent %s is not a real directory", dir)
			}
		}
	}
	dest := filepath.Join(dir, filepath.Base(destRel))
	if beforeLink != nil {
		if err := beforeLink(); err != nil {
			return "", err
		}
	}
	if err := os.Link(src, dest); err != nil {
		return dest, fmt.Errorf("cannot publish %s without overwriting: %w", dest, err)
	}
	return dest, nil
}

// stagedFiles leaves validation to publish so a symlink produces a warning.
func (stage downloadStage) stagedFiles() ([]string, error) {
	var files []string
	err := filepath.WalkDir(stage.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == stage.dir {
			return err
		}
		atRoot := filepath.Dir(path) == stage.dir
		if d.IsDir() {
			if atRoot && (fileops.IsStagingDirName(d.Name()) || d.Name() == scdlPublicationsDir) {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if atRoot && slices.Contains(scdlStageControls, name) || isIncompleteStageFile(name) {
			return nil
		}
		rel, err := filepath.Rel(stage.dir, path)
		if err != nil {
			return err
		}
		files = append(files, rel)
		return nil
	})
	return files, err
}
