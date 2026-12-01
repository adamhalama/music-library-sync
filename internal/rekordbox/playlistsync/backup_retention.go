package playlistsync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	backupPrefix           = "rekordbox-dir-before-playlist-sync-"
	backupTimeLayout       = "20060102-150405"
	automaticBackupsToKeep = 5
)

var backupNamePattern = regexp.MustCompile("^" + backupPrefix + `[0-9]{8}-[0-9]{6}$`)
var errBackupMountPoint = errors.New("contains a mount point")

type IgnoredBackup struct {
	Path   string
	Reason string
}

type BackupRetentionPlan struct {
	Keep    []string
	Delete  []string
	Ignored []IgnoredBackup
	Warning string

	root, newBackup string
	rootInfo        fs.FileInfo
	entries         map[string]fs.FileInfo
}

type DeletedBackup struct {
	Path       string `json:"path"`
	BytesFreed *int64 `json:"bytes_freed,omitempty"`
}

type BackupPruneResult struct {
	Kept       int             `json:"kept"`
	Deleted    []DeletedBackup `json:"deleted,omitempty"`
	BytesFreed *int64          `json:"bytes_freed,omitempty"`
	Warnings   []string        `json:"warnings,omitempty"`
}

// PlanBackupRetention reads only direct children and returns absolute paths.
func PlanBackupRetention(backupRoot, dbDir, newBackup string) BackupRetentionPlan {
	root, rootInfo, err := checkBackupRoot(backupRoot, dbDir)
	if err != nil {
		return BackupRetentionPlan{Warning: fmt.Sprintf("Backup cleanup skipped: %v", err)}
	}
	current, err := filepath.Abs(newBackup)
	if strings.TrimSpace(newBackup) == "" || err != nil || filepath.Dir(current) != root {
		return BackupRetentionPlan{Warning: fmt.Sprintf("Backup cleanup skipped: new backup %q must be a direct child of %q", newBackup, root)}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return BackupRetentionPlan{Warning: fmt.Sprintf("Backup cleanup skipped: read backup root: %v", err)}
	}

	type candidate struct {
		path string
		when time.Time
	}
	var candidates []candidate
	plan := BackupRetentionPlan{
		root: root, newBackup: current, rootInfo: rootInfo, entries: make(map[string]fs.FileInfo),
	}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		when, validName := automaticBackupTime(name)
		var reason string
		switch {
		case err != nil:
			reason = err.Error()
		case !validName:
			reason = "name is not an automatic backup timestamp"
		case !info.IsDir():
			reason = "not a real directory"
		default:
			candidates = append(candidates, candidate{path, when})
			plan.entries[path] = info
			continue
		}
		plan.Ignored = append(plan.Ignored, IgnoredBackup{Path: path, Reason: reason})
	}
	if err := checkBackupDirectory(os.Lstat, newBackup, plan.entries[current]); err != nil {
		plan.Warning = fmt.Sprintf("Backup cleanup skipped: new backup %q is not a real automatic backup directory under %q", newBackup, root)
		return plan
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].when.After(candidates[j].when) })
	for i, backup := range candidates {
		if i < automaticBackupsToKeep {
			plan.Keep = append(plan.Keep, backup.path)
		} else {
			plan.Delete = append(plan.Delete, backup.path)
		}
		if backup.path == current && i >= automaticBackupsToKeep {
			plan.Warning = fmt.Sprintf("Backup cleanup skipped: new backup %q is outside the newest %d by timestamp", current, automaticBackupsToKeep)
		}
	}
	if plan.Warning != "" {
		plan.Keep = append(plan.Keep, plan.Delete...)
		plan.Delete = nil
	}
	return plan
}

func automaticBackupTime(name string) (time.Time, bool) {
	if !backupNamePattern.MatchString(name) {
		return time.Time{}, false
	}
	stamp := strings.TrimPrefix(name, backupPrefix)
	// Interpret the stored wall-clock timestamps uniformly, including across DST.
	when, err := time.Parse(backupTimeLayout, stamp)
	return when, err == nil && when.Format(backupTimeLayout) == stamp
}

func checkBackupRoot(backupRoot, dbDir string) (string, fs.FileInfo, error) {
	if strings.TrimSpace(backupRoot) == "" || strings.TrimSpace(dbDir) == "" {
		return "", nil, fmt.Errorf("backup root and Rekordbox directory must both be set")
	}
	root, err := filepath.Abs(backupRoot)
	if err != nil {
		return "", nil, err
	}
	if filepath.Dir(root) == root {
		return "", nil, fmt.Errorf("backup root %q is a filesystem root", root)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", nil, fmt.Errorf("inspect backup root: %w", err)
	}
	if !info.IsDir() {
		return "", nil, fmt.Errorf("backup root %q is not a real directory", root)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", nil, fmt.Errorf("resolve backup root: %w", err)
	}
	if filepath.Dir(resolvedRoot) == resolvedRoot {
		return "", nil, fmt.Errorf("backup root %q resolves to a filesystem root", root)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil, fmt.Errorf("resolve home directory: %w", err)
	}
	absHome, err := filepath.Abs(home)
	if err != nil {
		return "", nil, err
	}
	homeInfo, err := os.Stat(home)
	if err != nil && !os.IsNotExist(err) {
		return "", nil, fmt.Errorf("inspect home directory: %w", err)
	}
	if root == absHome || (homeInfo != nil && os.SameFile(info, homeInfo)) {
		return "", nil, fmt.Errorf("backup root %q is the home directory", root)
	}
	absDB, err := filepath.Abs(dbDir)
	if err != nil {
		return "", nil, err
	}
	if pathsOverlap(root, absDB) {
		return "", nil, fmt.Errorf("backup root %q overlaps the live Rekordbox directory %q", root, dbDir)
	}
	resolvedDB, err := filepath.EvalSymlinks(dbDir)
	if err != nil {
		return "", nil, fmt.Errorf("resolve live Rekordbox directory: %w", err)
	}
	resolvedDB, err = filepath.Abs(resolvedDB)
	if err != nil {
		return "", nil, err
	}
	dbInfo, err := os.Stat(resolvedDB)
	if err != nil {
		return "", nil, fmt.Errorf("inspect live Rekordbox directory: %w", err)
	}
	if resolvedPathsOverlap(resolvedRoot, info, resolvedDB, dbInfo) {
		return "", nil, fmt.Errorf("backup root %q overlaps the live Rekordbox directory %q", root, dbDir)
	}
	children, err := os.ReadDir(resolvedDB)
	if err != nil {
		return "", nil, fmt.Errorf("read live Rekordbox directory: %w", err)
	}
	for _, child := range children {
		path := filepath.Join(resolvedDB, child.Name())
		childInfo, err := os.Lstat(path)
		if err != nil {
			return "", nil, fmt.Errorf("inspect live Rekordbox entry: %w", err)
		}
		if childInfo.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		targetInfo, err := os.Stat(target)
		if err == nil && resolvedPathsOverlap(resolvedRoot, info, target, targetInfo) {
			return "", nil, fmt.Errorf("backup root %q overlaps the target of live Rekordbox symlink %q", root, path)
		}
	}
	return root, info, nil
}

func pathsOverlap(a, b string) bool {
	sep := string(filepath.Separator)
	return a == b || strings.HasPrefix(a, strings.TrimSuffix(b, sep)+sep) || strings.HasPrefix(b, strings.TrimSuffix(a, sep)+sep)
}

func resolvedPathsOverlap(a string, aInfo fs.FileInfo, b string, bInfo fs.FileInfo) bool {
	// Compare identities too, for case-insensitive filesystems and path aliases.
	return pathsOverlap(a, b) || hasAncestor(b, aInfo) || hasAncestor(a, bInfo)
}

func hasAncestor(path string, ancestor fs.FileInfo) bool {
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(info, ancestor) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

// PruneBackups applies the read-only selection. A nil remove uses (*os.Root).RemoveAll.
// A same-named entry swapped in after the final identity check could be removed within the pinned backup root.
func PruneBackups(ctx context.Context, backupRoot, dbDir, newBackup string, remove func(*os.Root, string) error) *BackupPruneResult {
	plan := PlanBackupRetention(backupRoot, dbDir, newBackup)
	return plan.prune(ctx, dbDir, remove)
}

func (plan BackupRetentionPlan) prune(ctx context.Context, dbDir string, remove func(*os.Root, string) error) *BackupPruneResult {
	var total int64
	result := &BackupPruneResult{Kept: len(plan.Keep), BytesFreed: &total}
	if plan.Warning != "" {
		result.Warnings = append(result.Warnings, plan.Warning)
		return result
	}
	if err := ctx.Err(); err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: %v", err))
		return result
	}
	if len(plan.Delete) == 0 {
		return result
	}
	root, err := os.OpenRoot(plan.root)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: open backup root: %v", err))
		return result
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: inspect opened backup root: %v", err))
		return result
	}
	if !os.SameFile(info, plan.rootInfo) {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: backup root %q is no longer the expected directory", plan.root))
		return result
	}
	if remove == nil {
		remove = (*os.Root).RemoveAll
	}
	for _, path := range plan.Delete {
		if err := ctx.Err(); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: %v", err))
			break
		}
		if err := plan.checkKeptBackup(); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: %v", err))
			break
		}
		name := filepath.Base(path)
		if err := checkBackupDirectory(root.Lstat, name, plan.entries[path]); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Skipping old backup %q: %v", path, err))
			continue
		}
		size, err := backupSize(path, plan.rootInfo, backupDeviceID)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Skipping old backup %q: %v", path, err))
			continue
		}
		if err := plan.recheckBackupRoot(dbDir); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: %v", err))
			break
		}
		if err := checkBackupDirectory(root.Lstat, name, plan.entries[path]); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Skipping old backup %q: %v", path, err))
			continue
		}
		// Measuring a backup can take time, so check again just before removing it.
		if err := ctx.Err(); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: %v", err))
			break
		}
		if err := remove(root, name); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Could not remove old backup %q: %v", path, err))
			continue
		}
		result.Deleted = append(result.Deleted, DeletedBackup{Path: path, BytesFreed: size})
		if size == nil || *size > math.MaxInt64-total {
			result.BytesFreed = nil
		} else {
			total += *size
		}
	}
	return result
}

func (plan BackupRetentionPlan) recheckBackupRoot(dbDir string) error {
	if _, _, err := checkBackupRoot(plan.root, dbDir); err != nil {
		return err
	}
	return plan.checkKeptBackup()
}

func (plan BackupRetentionPlan) checkKeptBackup() error {
	if err := checkBackupDirectory(os.Lstat, plan.root, plan.rootInfo); err != nil {
		return err
	}
	return checkBackupDirectory(os.Lstat, plan.newBackup, plan.entries[plan.newBackup])
}

func checkBackupDirectory(lstat func(string) (fs.FileInfo, error), path string, previous fs.FileInfo) error {
	info, err := lstat(path)
	if err != nil {
		return err
	}
	if previous == nil || !info.IsDir() || !os.SameFile(previous, info) {
		return fmt.Errorf("%q is no longer the expected directory", path)
	}
	return nil
}

func backupSize(path string, rootInfo fs.FileInfo, deviceID func(fs.FileInfo) (uint64, bool)) (*int64, error) {
	// Check the candidate itself against its parent before walking its contents.
	device, ok := deviceID(rootInfo)
	if !ok {
		return nil, errBackupMountPoint
	}
	var size int64
	sizeKnown := true
	err := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			if entry == nil {
				return errBackupMountPoint
			}
			// A directory read failure makes the size unknown. Keep checking siblings.
			sizeKnown = false
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return errBackupMountPoint
		}
		entryDevice, ok := deviceID(info)
		if !ok || entryDevice != device {
			return errBackupMountPoint
		}
		if info.IsDir() || !sizeKnown {
			return nil
		}
		if info.Size() > math.MaxInt64-size {
			sizeKnown = false
			return nil
		}
		size += info.Size()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !sizeKnown {
		return nil, nil
	}
	return &size, nil
}
