package engine

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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

func (s *Syncer) cleanupDownloadStage(sourceID string, stage downloadStage) {
	if err := os.RemoveAll(stage.dir); err != nil {
		s.stageWarning(sourceID, fmt.Errorf("remove staging directory %s: %w", stage.dir, err))
	}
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
		if source.Adapter.Kind == "scdl" && !source.Sync.AppendOnly {
			stage := downloadStage{dir: path, target: target}
			if err := recoverSCDLDownloadStage(stage, source, defaults); err != nil {
				recoveryErr := fmt.Errorf("recover state for leftover stage %s: %w", path, err)
				if !errors.Is(err, errSCDLStageStateLocationChanged) {
					return recoveryErr
				}
				s.stageWarning(source.ID, recoveryErr)
			}
		}
		s.stageWarning(source.ID, fmt.Errorf("removing leftover staging directory %s containing %d file(s)", path, count))
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

func stageControlName(name string) bool {
	name = strings.ToLower(name)
	if fileops.IsStagingDirName(name) || strings.Contains(name, ".part-frag") {
		return true
	}
	switch filepath.Ext(name) {
	case ".part", ".ytdl", ".temp", ".tmp", ".lock", ".crdownload", ".download":
		return true
	}
	// yt-dlp also uses names such as song.temp.mp3.
	return strings.Contains(name, ".temp.")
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
	if !filepath.IsLocal(rel) || strings.ContainsAny(rel, "\r\n") || filepath.Clean(rel) == "." {
		return false
	}
	for _, name := range strings.Split(filepath.ToSlash(rel), "/") {
		if name == ".." || stageControlName(name) {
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
	if err := os.Link(src, dest); err != nil {
		return "", fmt.Errorf("cannot publish %s without overwriting: %w", dest, err)
	}
	// Cleanup also removes the staged name if unlinking it here fails.
	_ = os.Remove(src)
	return dest, nil
}

// stagedFiles leaves validation to publish so a symlink produces a warning.
func (stage downloadStage) stagedFiles() ([]string, error) {
	var files []string
	err := filepath.WalkDir(stage.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == stage.dir {
			return err
		}
		if stageControlName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			rel, err := filepath.Rel(stage.dir, path)
			if err != nil {
				return err
			}
			files = append(files, rel)
		}
		return nil
	})
	return files, err
}

func (s *Syncer) publishDownloadFiles(sourceID string, stage downloadStage, files []string) map[string]string {
	published := make(map[string]string, len(files))
	for _, rel := range files {
		path, err := stage.publish(rel, rel)
		if err != nil {
			s.stageWarning(sourceID, fmt.Errorf("staged file %s: %w", rel, err))
			continue
		}
		published[rel] = path
	}
	return published
}
