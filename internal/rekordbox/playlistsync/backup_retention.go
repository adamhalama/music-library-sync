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
var errBackupPathsChanged = errors.New("backup cleanup paths changed")

type IgnoredBackup struct {
	Path   string
	Reason string
}

type BackupRetentionPlan struct {
	Keep    []string
	Delete  []string
	Ignored []IgnoredBackup
	Warning string

	paths   BackupRetentionPaths
	root    string
	entries map[string]fs.FileInfo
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

// BackupRetentionPaths records the directories as they existed before a library write.
type BackupRetentionPaths struct {
	root, live, newest             string
	rootInfo, liveInfo, newestInfo fs.FileInfo
	liveTarget                     fs.FileInfo
	err                            error
}

// CaptureBackupRetentionPaths records the identities immediately after the new backup is created.
func CaptureBackupRetentionPaths(backupRoot, dbDir, newBackup string) BackupRetentionPaths {
	paths := BackupRetentionPaths{root: backupRoot, live: dbDir, newest: newBackup}
	for _, dir := range []struct {
		path string
		info *fs.FileInfo
	}{
		{backupRoot, &paths.rootInfo},
		{dbDir, &paths.liveInfo},
		{newBackup, &paths.newestInfo},
	} {
		info, err := os.Lstat(dir.path)
		if err != nil {
			paths.err = err
			return paths
		}
		*dir.info = info
	}
	paths.liveTarget, paths.err = os.Stat(dbDir)
	return paths
}

func (paths BackupRetentionPaths) recheck() error {
	if paths.err != nil {
		return paths.err
	}
	for _, dir := range []struct {
		path, label string
		info        fs.FileInfo
	}{
		{paths.root, "backup root", paths.rootInfo},
		{paths.live, "live Rekordbox directory", paths.liveInfo},
		{paths.newest, "new backup", paths.newestInfo},
	} {
		info, err := os.Lstat(dir.path)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", dir.label, err)
		}
		if dir.info == nil || !os.SameFile(info, dir.info) {
			return fmt.Errorf("%s %q is no longer the expected directory", dir.label, dir.path)
		}
	}
	info, err := os.Stat(paths.live)
	if err != nil {
		return fmt.Errorf("inspect live Rekordbox directory target: %w", err)
	}
	if paths.liveTarget == nil || !info.IsDir() || !os.SameFile(info, paths.liveTarget) {
		return fmt.Errorf("live Rekordbox directory %q no longer resolves to the expected directory", paths.live)
	}
	return nil
}

// PlanBackupRetention checks the live library and selects only direct children of the backup root.
func PlanBackupRetention(backupRoot, dbDir, newBackup string) BackupRetentionPlan {
	return CaptureBackupRetentionPaths(backupRoot, dbDir, newBackup).plan()
}

func (paths BackupRetentionPaths) plan() BackupRetentionPlan {
	if err := paths.recheck(); err != nil {
		return BackupRetentionPlan{Warning: fmt.Sprintf("Backup cleanup skipped: %v", err)}
	}
	root, rootInfo, err := checkBackupRoot(paths.root, paths.live, true)
	if err != nil {
		return BackupRetentionPlan{Warning: fmt.Sprintf("Backup cleanup skipped: %v", err)}
	}
	if !os.SameFile(rootInfo, paths.rootInfo) {
		return BackupRetentionPlan{Warning: fmt.Sprintf("Backup cleanup skipped: backup root %q is no longer the expected directory", root)}
	}
	current, err := filepath.Abs(paths.newest)
	if strings.TrimSpace(paths.newest) == "" || err != nil || filepath.Dir(current) != root {
		return BackupRetentionPlan{Warning: fmt.Sprintf("Backup cleanup skipped: new backup %q must be a direct child of %q", paths.newest, root)}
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
	plan := BackupRetentionPlan{root: root, paths: paths, entries: make(map[string]fs.FileInfo)}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		when, validName := automaticBackupTime(name)
		var reason string
		switch {
		case err != nil && validName:
			plan.Warning = fmt.Sprintf("Backup cleanup skipped: inspect automatic backup: %v", err)
			return plan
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
	if info := plan.entries[current]; info == nil || !os.SameFile(info, paths.newestInfo) {
		plan.Warning = fmt.Sprintf("Backup cleanup skipped: new backup %q is not the expected automatic backup directory under %q", paths.newest, root)
		return plan
	}
	if err := paths.recheck(); err != nil {
		plan.Warning = fmt.Sprintf("Backup cleanup skipped: %v", err)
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

func checkBackupRoot(backupRoot, dbDir string, walkLibrary bool) (string, fs.FileInfo, error) {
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
	if err := checkLiveLibrary(dbDir, resolvedRoot, info, walkLibrary); err != nil {
		return "", nil, err
	}
	return root, info, nil
}

func pathsOverlap(a, b string) bool {
	return pathWithin(a, b) || pathWithin(b, a)
}

func pathWithin(path, dir string) bool {
	sep := string(filepath.Separator)
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, sep)+sep)
}

func resolvedPathsOverlap(a string, aInfo fs.FileInfo, b string, bInfo fs.FileInfo) bool {
	// Compare identities too, for case-insensitive filesystems and path aliases.
	return pathsOverlap(a, b) || hasAncestor(b, aInfo) || hasAncestor(a, bInfo)
}

func hasAncestor(path string, ancestor fs.FileInfo) bool {
	if ancestor == nil {
		return false
	}
	for {
		if info, err := os.Lstat(path); err == nil && os.SameFile(info, ancestor) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

// PruneBackups applies the read-only selection after a verified library write.
// On Linux a same-filesystem bind mount is not detected.
// Cleanup does not check whether collection tracks are stored inside old backup folders.
func PruneBackups(ctx context.Context, paths BackupRetentionPaths, beforeRemove func(string) error) *BackupPruneResult {
	return paths.plan().prune(ctx, beforeRemove)
}

func (plan BackupRetentionPlan) prune(ctx context.Context, beforeRemove func(string) error) *BackupPruneResult {
	var total backupBytes
	result := &BackupPruneResult{Kept: len(plan.Keep), BytesFreed: total.value()}
	stop := func(err error) {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Backup cleanup stopped: %v", err))
	}
	if plan.Warning != "" {
		result.Warnings = append(result.Warnings, plan.Warning)
		return result
	}
	if err := ctx.Err(); err != nil {
		stop(err)
		return result
	}
	if len(plan.Delete) == 0 {
		return result
	}
	root, err := openBackupRemovalRoot(plan.root, plan.paths)
	if err != nil {
		stop(err)
		return result
	}
	defer root.close()

	walkLibrary := true
	for _, path := range plan.Delete {
		if err := ctx.Err(); err != nil {
			stop(err)
			break
		}
		name := filepath.Base(path)
		entry, err := root.inspect(ctx, name, plan.entries[path])
		if err == nil && beforeRemove != nil {
			err = beforeRemove(name)
		}
		if err != nil {
			if canceled := ctx.Err(); canceled != nil {
				stop(canceled)
				break
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf("Could not remove old backup %q: %v", path, err))
			continue
		}
		if err := plan.checkKeptBackups(walkLibrary); err != nil {
			stop(err)
			break
		}
		walkLibrary = false

		var freed backupBytes
		err = root.remove(ctx, entry, &freed)
		total.add(freed)
		if errors.Is(err, errBackupPathsChanged) {
			stop(err)
			break
		}
		if err != nil {
			if canceled := ctx.Err(); canceled != nil {
				stop(canceled)
				break
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf("Could not remove old backup %q: %v", path, err))
			continue
		}
		result.Deleted = append(result.Deleted, DeletedBackup{Path: path, BytesFreed: freed.value()})
	}
	result.BytesFreed = total.value()
	return result
}

func (plan BackupRetentionPlan) checkKeptBackups(walkLibrary bool) error {
	if err := plan.paths.recheck(); err != nil {
		return err
	}
	if _, _, err := checkBackupRoot(plan.root, plan.paths.live, walkLibrary); err != nil {
		return err
	}
	// The live walk may take time. Revalidate the paths just before removal.
	if err := plan.paths.recheck(); err != nil {
		return err
	}
	for _, path := range plan.Keep {
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect kept backup: %w", err)
		}
		if !info.IsDir() || !os.SameFile(plan.entries[path], info) {
			return fmt.Errorf("kept backup %q is no longer the expected directory", path)
		}
	}
	return nil
}

type backupBytes struct {
	size     int64
	overflow bool
}

func (b *backupBytes) add(other backupBytes) {
	if other.overflow || other.size < 0 || other.size > math.MaxInt64-b.size {
		b.overflow = true
		return
	}
	b.size += other.size
}

func (b backupBytes) value() *int64 {
	if b.overflow {
		return nil
	}
	return &b.size
}
