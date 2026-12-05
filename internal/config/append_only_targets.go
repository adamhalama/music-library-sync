package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jaa/update-downloads/internal/fileops"
)

type AppendOnlyTargets []string

func (cfg Config) AppendOnlyTargets() (AppendOnlyTargets, error) {
	var targets AppendOnlyTargets
	for _, source := range cfg.Sources {
		if !source.Sync.AppendOnly {
			continue
		}
		target, err := ResolveTargetDir(source.TargetDir)
		if err != nil {
			return nil, fmt.Errorf("resolve append-only target for %s: %w", source.ID, err)
		}
		target, err = filepath.Abs(target)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, nil
}

func (targets AppendOnlyTargets) Contains(path string) (bool, error) {
	if len(targets) == 0 || path == "" {
		return false, nil
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	resolved, err := fileops.ResolveSymlinks(path)
	if err != nil {
		return false, err
	}
	for _, target := range targets {
		for _, candidate := range []string{path, resolved} {
			relative, err := filepath.Rel(target, candidate)
			if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return true, nil
			}
		}
		info, err := os.Stat(target)
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if info == nil {
			continue
		}
		// Directory identity also catches spelling aliases on case-insensitive filesystems.
		for candidate := resolved; ; candidate = filepath.Dir(candidate) {
			if ancestor, err := os.Stat(candidate); err == nil && os.SameFile(info, ancestor) {
				return true, nil
			}
			if candidate == filepath.Dir(candidate) {
				break
			}
		}
	}
	return false, nil
}
