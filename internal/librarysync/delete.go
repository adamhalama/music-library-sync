package librarysync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

const (
	quarantineStatusQuarantined = "quarantined"
	quarantineStatusAbsent      = "absent"
	quarantineStatusKept        = "kept"
	quarantineStatusFailed      = "failed"
	quarantineStatusUnknown     = "unknown"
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
	LocalStatus     string `json:"local_status"`
	PeerStatus      string `json:"peer_status"`
	LocalQuarantine string `json:"local_quarantine,omitempty"`
	PeerQuarantine  string `json:"peer_quarantine,omitempty"`
	Error           string `json:"error,omitempty"`
}

type QuarantineEntry struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size,omitempty"`
	ModTime time.Time `json:"mtime,omitempty"`
	SHA256  string    `json:"sha256,omitempty"`
	Absent  bool      `json:"absent,omitempty"`
}

type QuarantineResult struct {
	Path       string `json:"path"`
	Status     string `json:"status"`
	Quarantine string `json:"quarantine,omitempty"`
	Error      string `json:"error,omitempty"`
}

func (l *Library) protected(path string) bool {
	return hiddenPath(path) || l.appendOnly(path) || l.state[comparisonKey(path)]
}

// Quarantine validates expectedRoot and moves each planned file into this
// machine's .udl-quarantine directory, verifying planned absences too.
func Quarantine(ctx context.Context, cfg config.Config, expectedRoot string, entries []QuarantineEntry) ([]QuarantineResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	l, err := localRecords(cfg)
	if err != nil {
		return nil, err
	}
	if err := checkExpectedRoot(l.root, expectedRoot); err != nil {
		return nil, err
	}
	return quarantineEntriesPlatform(ctx, l, entries)
}

func (l *Library) PlanDelete(ctx context.Context, paths []string) ([]DeleteItem, error) {
	l, _, err := l.withPeerPolicy(ctx)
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
		if item.Local != nil {
			item.Local.SHA256, err = l.local.Hash(ctx, item.Path)
			if err != nil {
				return nil, deletePlanError("local", item.Path, err)
			}
		}
		item.Peer, err = l.peer.DeleteStat(ctx, item.Path)
		if err != nil {
			return nil, deletePlanError("peer", item.Path, err)
		}
		if item.Peer != nil {
			item.Peer.SHA256, err = l.peer.Hash(ctx, item.Path)
			if err != nil {
				return nil, deletePlanError("peer", item.Path, err)
			}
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

func initialSideStatus(file *File) string {
	if file == nil {
		return quarantineStatusAbsent
	}
	return quarantineStatusKept
}

func quarantineEntryFromFile(path string, file *File) QuarantineEntry {
	if file == nil {
		return QuarantineEntry{Path: path, Absent: true}
	}
	return QuarantineEntry{
		Path:    path,
		Size:    file.Size,
		ModTime: file.ModTime,
		SHA256:  file.SHA256,
	}
}

func (l *Library) ApplyDelete(ctx context.Context, plan []DeleteItem) ([]DeleteResult, error) {
	failAll := func(err error, peerUnknown bool) ([]DeleteResult, error) {
		results := make([]DeleteResult, 0, len(plan))
		for _, item := range plan {
			ps := initialSideStatus(item.Peer)
			if peerUnknown {
				ps = quarantineStatusUnknown
			}
			results = append(results, DeleteResult{
				DeleteItem:  item,
				LocalStatus: initialSideStatus(item.Local),
				PeerStatus:  ps,
				Error:       err.Error(),
			})
		}
		return results, err
	}

	// Rebuild local protections from disk and re-fetch peer policy before moving anything.
	fresh, err := newLocalLibrary(l.cfg, l.settings, l.peer)
	if err != nil {
		return failAll(err, false)
	}
	if _, isDefault := l.local.(localFS); !isDefault {
		fresh.local = l.local
	}
	scoped, peer, err := fresh.withPeerPolicy(ctx)
	if err != nil {
		return failAll(err, false)
	}
	if err := scoped.local.Check(ctx); err != nil {
		return failAll(fmt.Errorf("access local library before quarantine: %w", err), false)
	}
	if err := scoped.peer.Check(ctx); err != nil {
		return failAll(fmt.Errorf("access peer library before quarantine: %w", err), false)
	}

	// Re-check protection and planned state (presence/absence, size, mtime, hash)
	// for every planned item before moving anything.
	for _, item := range plan {
		if !validRelative(item.Path) || item.Path == "." || scoped.protected(item.Path) {
			return failAll(fmt.Errorf("protected library path %q", item.Path), false)
		}
		if err := unchangedWithHash(ctx, scoped.local, item.Path, item.Local); err != nil {
			return failAll(err, false)
		}
		if err := unchangedWithHash(ctx, scoped.peer, item.Path, item.Peer); err != nil {
			return failAll(err, false)
		}
	}

	results := make([]DeleteResult, 0, len(plan))
	failed := 0
	for _, item := range plan {
		result := DeleteResult{
			DeleteItem:  item,
			LocalStatus: initialSideStatus(item.Local),
			PeerStatus:  initialSideStatus(item.Peer),
		}
		peerEntry := quarantineEntryFromFile(item.Path, item.Peer)
		peerRes, peerErr := peer.quarantine(ctx, []QuarantineEntry{peerEntry})
		if peerErr != nil {
			result.PeerStatus = quarantineStatusUnknown
			result.Error = fmt.Sprintf("peer quarantine outcome unknown: %v", peerErr)
			failed++
			results = append(results, result)
			continue
		}
		pr := peerRes[0]
		result.PeerStatus = pr.Status
		result.PeerQuarantine = pr.Quarantine
		peerOK := (item.Peer == nil && pr.Status == quarantineStatusAbsent) ||
			(item.Peer != nil && pr.Status == quarantineStatusQuarantined)
		if !peerOK || pr.Error != "" {
			if pr.Error != "" {
				result.Error = pr.Error
			} else {
				result.Error = fmt.Sprintf("peer quarantine did not complete for %q (status %s)", item.Path, pr.Status)
			}
			failed++
			results = append(results, result)
			continue
		}

		localEntry := quarantineEntryFromFile(item.Path, item.Local)
		localRes, localErr := quarantineEntriesPlatform(ctx, scoped, []QuarantineEntry{localEntry})
		if localErr != nil {
			result.LocalStatus = quarantineStatusFailed
			result.Error = localErr.Error()
			failed++
			results = append(results, result)
			continue
		}
		lr := localRes[0]
		result.LocalStatus = lr.Status
		result.LocalQuarantine = lr.Quarantine
		localOK := (item.Local == nil && lr.Status == quarantineStatusAbsent) ||
			(item.Local != nil && lr.Status == quarantineStatusQuarantined)
		if !localOK || lr.Error != "" {
			if lr.Error != "" {
				result.Error = lr.Error
			} else {
				result.Error = fmt.Sprintf("local quarantine did not complete for %q (status %s)", item.Path, lr.Status)
			}
			failed++
		}
		results = append(results, result)
	}
	if failed != 0 {
		return results, fmt.Errorf("could not complete quarantine for %d of %d files", failed, len(plan))
	}
	return results, nil
}

func unchangedWithHash(ctx context.Context, fs filesystem, path string, planned *File) error {
	current, err := fs.DeleteStat(ctx, path)
	if err != nil {
		return err
	}
	if (planned == nil) != (current == nil) ||
		(planned != nil && !sameDeleteFile(planned, current)) {
		return fmt.Errorf("%q changed after the delete plan was shown", path)
	}
	if planned != nil {
		sum, err := fs.Hash(ctx, path)
		if err != nil {
			return err
		}
		if sum != planned.SHA256 {
			return fmt.Errorf("%q changed after the delete plan was shown", path)
		}
	}
	return nil
}

func sameDeleteFile(planned, current *File) bool {
	return planned.Size == current.Size && planned.ModTime.Equal(current.ModTime) &&
		(planned.info == nil || os.SameFile(planned.info, current.info))
}
