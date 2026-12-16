package librarysync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/fileops"
)

type folderSample struct {
	inSync, local int
	sequence      int64
	staging       string
}

func (s Scanner) waitSettled(ctx context.Context) (*syncthingStatus, error) {
	var previous folderSample
	var stableSince time.Time
	for {
		status, err := s.syncthing(ctx)
		if err != nil {
			return nil, fmt.Errorf("wait for Syncthing to settle: %w", err)
		}
		staging, err := stageSnapshot(ctx, s.settings.Root)
		if err != nil {
			return nil, fmt.Errorf("inspect library staging: %w", err)
		}
		sample := folderSample{*status.InSyncFiles, *status.LocalFiles, *status.Sequence, staging}
		now := time.Now()
		switch {
		case status.State != "idle" || *status.NeedFiles != 0:
			stableSince = time.Time{}
		case stableSince.IsZero() || sample != previous:
			stableSince = now
		case now.Sub(stableSince) >= s.settle:
			return status, nil
		}
		previous = sample
		if err := pause(ctx, s.poll); err != nil {
			return nil, fmt.Errorf("wait for Syncthing to settle: %w", err)
		}
	}
}

func stageSnapshot(ctx context.Context, root string) (string, error) {
	var snapshot strings.Builder
	var stage string
	root, err := fileops.ResolveSymlinks(root)
	if err != nil {
		return "", err
	}
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if errors.Is(err, fs.ErrNotExist) && path != root {
			// Active writers can clean up between ReadDir and Info.
			fmt.Fprintf(&snapshot, "%q vanished\n", path)
			return nil
		}
		if err != nil {
			return err
		}
		if path == root {
			if !entry.IsDir() {
				return fmt.Errorf("library root %q is not a directory", root)
			}
			return nil
		}
		if stage != "" && path != stage && !strings.HasPrefix(path, stage+string(filepath.Separator)) {
			stage = ""
		}
		if stage == "" && entry.IsDir() {
			// Every udl writer stages under a .udl-* directory: downloads,
			// append-only runs (including older builds' .udl-append-*),
			// promotions and transfers. Syncthing ignores them all.
			if fileops.IsStagingDirName(entry.Name()) {
				stage = path
			} else if ignoredPath(entry.Name()) {
				return filepath.SkipDir
			}
		}
		if stage == "" {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(&snapshot, "%q vanished\n", path)
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(&snapshot, "%q %d %d\n", path, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return snapshot.String(), err
}
