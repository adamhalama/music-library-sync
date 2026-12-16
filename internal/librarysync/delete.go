package librarysync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type InvalidPathError struct{ Err error }

func (e *InvalidPathError) Error() string { return e.Err.Error() }
func (e *InvalidPathError) Unwrap() error { return e.Err }

type DeleteItem struct {
	Path      string `json:"path"`
	LocalPath string `json:"local_path"`
	PeerPath  string `json:"peer_path"`
	Local     *File  `json:"local"`
	Peer      *File  `json:"peer"`
}

type DeleteResult struct {
	DeleteItem
	LocalDeleted bool   `json:"local_deleted"`
	PeerDeleted  bool   `json:"peer_deleted"`
	Error        string `json:"error,omitempty"`
}

func (l *Library) protected(path string) bool {
	return hiddenPath(path) || l.appendOnly(path) || l.state[comparisonKey(path)]
}

func (l *Library) PlanDelete(ctx context.Context, paths []string) ([]DeleteItem, error) {
	l, err := l.withPeerRecords(ctx)
	if err != nil {
		return nil, err
	}
	plan := make([]DeleteItem, 0, len(paths))
	seen := make(map[string]bool)
	for _, supplied := range paths {
		if strings.HasSuffix(supplied, string(filepath.Separator)) || filepath.Base(supplied) == "." {
			return nil, &InvalidPathError{fmt.Errorf("expected a regular file path, got %q", supplied)}
		}
		full := supplied
		if !filepath.IsAbs(supplied) {
			full = l.settings.Root + string(filepath.Separator) + supplied
		}
		for _, root := range []string{l.settings.Root, l.root} {
			lexical, err := filepath.Rel(root, full)
			if err == nil && validRelative(filepath.ToSlash(lexical)) && l.protected(filepath.ToSlash(lexical)) {
				return nil, &InvalidPathError{fmt.Errorf("protected library path %q", supplied)}
			}
		}
		relative, err := RelativePath(l.settings.Root, full)
		if err != nil {
			return nil, &InvalidPathError{err}
		}
		if relative == "." || l.protected(relative) {
			return nil, &InvalidPathError{fmt.Errorf("protected library path %q", supplied)}
		}
		if seen[relative] {
			continue
		}
		seen[relative] = true
		localPath, _ := PeerPath(l.settings.Root, relative)
		peerPath, _ := PeerPath(l.settings.Peer.Root, relative)
		plan = append(plan, DeleteItem{Path: relative, LocalPath: localPath, PeerPath: peerPath})
	}
	if err := l.local.Check(ctx); err != nil {
		return nil, fmt.Errorf("access local library: %w", err)
	}
	if err := l.peer.Check(ctx); err != nil {
		return nil, fmt.Errorf("access peer library: %w", err)
	}
	for i := range plan {
		item := &plan[i]
		var err error
		item.Local, err = l.local.DeleteStat(ctx, item.Path)
		if err != nil {
			return nil, deletePlanError("local", item.Path, err)
		}
		item.Peer, err = l.peer.DeleteStat(ctx, item.Path)
		if err != nil {
			return nil, deletePlanError("peer", item.Path, err)
		}
	}
	return plan, nil
}

func deletePlanError(side, path string, err error) error {
	wrapped := fmt.Errorf("inspect %s file %q: %w", side, path, err)
	if errors.Is(err, errSymlink) || errors.Is(err, errNotRegular) {
		return &InvalidPathError{wrapped}
	}
	return wrapped
}

func (l *Library) ApplyDelete(ctx context.Context, plan []DeleteItem) ([]DeleteResult, error) {
	results := make([]DeleteResult, 0, len(plan))
	if err := l.peer.Check(ctx); err != nil {
		err := fmt.Errorf("access peer library before deleting: %w", err)
		for _, item := range plan {
			results = append(results, DeleteResult{DeleteItem: item, Error: err.Error()})
		}
		return results, err
	}
	failed := 0
	for _, item := range plan {
		result := DeleteResult{DeleteItem: item}
		err := unchanged(ctx, l.local, item.Path, item.Local)
		if err == nil {
			err = unchanged(ctx, l.peer, item.Path, item.Peer)
		}
		if err == nil && item.Peer != nil {
			err = l.peer.Delete(ctx, item.Path, item.Peer)
			result.PeerDeleted = err == nil
		}
		if err == nil && item.Local != nil {
			err = l.local.Delete(ctx, item.Path, item.Local)
			result.LocalDeleted = err == nil
		}
		if err != nil {
			result.Error = err.Error()
			failed++
		}
		results = append(results, result)
	}
	if failed != 0 {
		return results, fmt.Errorf("could not complete deletion for %d of %d files", failed, len(plan))
	}
	return results, nil
}

func unchanged(ctx context.Context, fs filesystem, path string, planned *File) error {
	current, err := fs.DeleteStat(ctx, path)
	if err != nil {
		return err
	}
	if (planned == nil) != (current == nil) ||
		(planned != nil && !sameDeleteFile(planned, current)) {
		return fmt.Errorf("%q changed after the delete plan was shown", path)
	}
	return nil
}

func sameDeleteFile(planned, current *File) bool {
	return planned.Size == current.Size && planned.ModTime.Equal(current.ModTime) &&
		(planned.info == nil || os.SameFile(planned.info, current.info))
}
