package playlistsync

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	backupsToKeep = 5
	backupPrefix  = "rekordbox-dir-before-playlist-sync-"
	backupLayout  = "20060102-150405"
)

type BackupPruneResult struct {
	Deleted  []DeletedBackup `json:"deleted,omitempty"`
	Kept     int             `json:"kept"`
	Warnings []string        `json:"warnings,omitempty"`
}

type DeletedBackup struct {
	Path       string `json:"path"`
	BytesFreed *int64 `json:"bytes_freed,omitempty"`
}

// PruneBackups recognises backups by name. It does not check symlinks inside
// the live library, handle concurrent directory changes by other programs,
// or detect mount points inside backups.
func PruneBackups(backupRoot, dbDir, newBackup string) BackupPruneResult {
	return pruneBackups(backupRoot, dbDir, newBackup, os.RemoveAll)
}

func pruneBackups(backupRoot, dbDir, newBackup string, remove func(string) error) BackupPruneResult {
	root, rootErr := filepath.Abs(backupRoot)
	live, liveErr := filepath.Abs(dbDir)
	home, homeErr := os.UserHomeDir()
	info, statErr := os.Lstat(root)
	if strings.TrimSpace(backupRoot) == "" || rootErr != nil || liveErr != nil || homeErr != nil ||
		statErr != nil || !info.IsDir() || unsafeBackupRoot(root, live, home, info) {
		return BackupPruneResult{Warnings: []string{fmt.Sprintf("skipped old backup cleanup: unsafe backup root %q", backupRoot)}}
	}
	libraries, err := liveRekordboxLibraries()
	if err != nil {
		return BackupPruneResult{Warnings: []string{fmt.Sprintf("skipped old backup cleanup: could not inspect live Rekordbox libraries: %v", err)}}
	}
	resolvedRoot, resolveErr := filepath.EvalSymlinks(root)
	for _, library := range libraries {
		if backupPathsOverlap(root, library.configuredDir) || resolveErr == nil && backupPathsOverlap(resolvedRoot, library.dir) {
			return BackupPruneResult{Warnings: []string{fmt.Sprintf("skipped old backup cleanup: backup root overlaps live Rekordbox library %q", library.configuredDir)}}
		}
	}

	newPath, err := filepath.Abs(newBackup)
	if strings.TrimSpace(newBackup) == "" || err != nil || filepath.Dir(newPath) != root {
		return invalidNewBackup(newBackup)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return BackupPruneResult{Warnings: []string{fmt.Sprintf("could not list old backups: %v", err)}}
	}
	type candidate struct {
		path string
		time time.Time
	}
	var backups []candidate
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			continue
		}
		stamp, ok := strings.CutPrefix(entry.Name(), backupPrefix)
		when, err := time.Parse(backupLayout, stamp)
		if !ok || err != nil || when.Format(backupLayout) != stamp {
			continue
		}
		backups = append(backups, candidate{path, when})
	}
	slices.SortFunc(backups, func(a, b candidate) int { return b.time.Compare(a.time) })
	newIndex := slices.IndexFunc(backups, func(backup candidate) bool { return backup.path == newPath })
	if newIndex < 0 {
		return invalidNewBackup(newBackup)
	}
	result := BackupPruneResult{Kept: len(backups)}
	if newIndex >= backupsToKeep {
		result.Warnings = []string{fmt.Sprintf("skipped old backup cleanup: new backup %q is outside the newest %d", newBackup, backupsToKeep)}
		return result
	}
	for _, old := range backups[min(len(backups), backupsToKeep):] {
		bytes := backupSize(old.path)
		if err := remove(old.path); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("could not remove old backup %q: %v", old.path, err))
			continue
		}
		result.Deleted = append(result.Deleted, DeletedBackup{Path: old.path, BytesFreed: bytes})
		result.Kept--
	}
	return result
}

func invalidNewBackup(path string) BackupPruneResult {
	return BackupPruneResult{Warnings: []string{fmt.Sprintf("skipped old backup cleanup: invalid new backup %q", path)}}
}

func unsafeBackupRoot(root, live, home string, info fs.FileInfo) bool {
	homeInfo, homeStatErr := os.Stat(home)
	if filepath.Dir(root) == root || root == filepath.Clean(home) || homeStatErr == nil && os.SameFile(info, homeInfo) ||
		backupPathsOverlap(root, live) {
		return true
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	realHome, homeErr := filepath.EvalSymlinks(home)
	realLive, liveErr := filepath.EvalSymlinks(live)
	return filepath.Dir(resolved) == resolved || homeErr == nil && resolved == realHome ||
		liveErr == nil && backupPathsOverlap(resolved, realLive)
}

func backupPathsOverlap(a, b string) bool {
	inside := func(parent, child string) bool {
		parentInfo, parentErr := os.Stat(parent)
		for {
			// Path spellings can differ on case-insensitive filesystems.
			info, err := os.Stat(child)
			if parent == child || parentErr == nil && err == nil && os.SameFile(parentInfo, info) {
				return true
			}
			next := filepath.Dir(child)
			if next == child {
				return false
			}
			child = next
		}
	}
	return inside(a, b) || inside(b, a)
}

func backupSize(path string) *int64 {
	var bytes int64
	err := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			bytes += info.Size()
		}
		return err
	})
	if err != nil {
		return nil
	}
	return &bytes
}
