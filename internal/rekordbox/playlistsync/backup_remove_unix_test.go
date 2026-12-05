//go:build unix

package playlistsync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupRemovalStopsIfAnOpenedDirectoryMoves(t *testing.T) {
	for _, move := range []string{"candidate", "nested"} {
		t.Run(move, func(t *testing.T) {
			root, db, backups := retentionFixture(t, 6)
			nested := filepath.Join(backups[0], "nested")
			makeRetentionDir(t, nested)
			writeRetentionFile(t, filepath.Join(nested, "data"), "original data")
			plan := PlanBackupRetention(root, db, backups[5])
			handle, err := openBackupRemovalRoot(root, plan.paths)
			if err != nil {
				t.Fatal(err)
			}
			defer handle.close()
			entry, err := handle.inspect(t.Context(), filepath.Base(backups[0]), plan.entries[backups[0]])
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := handle.openChild(entry)
			if err != nil {
				t.Fatal(err)
			}
			defer candidate.close()
			child, err := candidate.openChild(entry.children[0])
			if err != nil {
				t.Fatal(err)
			}
			defer child.close()

			outside := filepath.Join(filepath.Dir(root), "moved")
			movedPath := nested
			sentinel := filepath.Join(outside, "data")
			if move == "candidate" {
				movedPath = backups[0]
				sentinel = filepath.Join(outside, "nested", "data")
			}
			if err := os.Rename(movedPath, outside); err != nil {
				t.Fatal(err)
			}
			makeRetentionDir(t, movedPath)
			var freed backupBytes
			err = child.remove(t.Context(), entry.children[0].children[0], &freed)
			if err == nil || !strings.Contains(err.Error(), "no longer the expected entry") || freed.size != 0 {
				t.Fatalf("unexpected removal: freed=%v err=%v", freed, err)
			}
			assertRetentionPath(t, sentinel, true)
		})
	}
}

func TestBackupRemovalRejectsOpenedDirectoryOnDifferentDevice(t *testing.T) {
	root, db, backups := retentionFixture(t, 6)
	plan := PlanBackupRetention(root, db, backups[5])
	handle, err := openBackupRemovalRoot(root, plan.paths)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.close()
	entry, err := handle.inspect(t.Context(), filepath.Base(backups[0]), plan.entries[backups[0]])
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a different device for the opened child without mounting a filesystem.
	handle.entry.stat.Dev++
	var freed backupBytes
	err = handle.remove(t.Context(), entry, &freed)
	if err == nil || !strings.Contains(err.Error(), "mount point") || freed.size != 0 {
		t.Fatalf("unexpected removal: freed=%v err=%v", freed, err)
	}
	assertRetentionPath(t, backups[0], true)
}

func TestBackupPruneKeepsCandidateBeyondDepthLimit(t *testing.T) {
	root, db, backups := retentionFixture(t, 7)
	dir := backups[1]
	for i := 0; i < maxBackupDepth; i++ {
		dir = filepath.Join(dir, "d")
	}
	makeRetentionDir(t, dir)
	sentinel := filepath.Join(backups[1], "data")
	writeRetentionFile(t, sentinel, "keep all of this backup")
	result := pruneRetentionFixture(t.Context(), root, db, backups[6], nil)
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "depth limit") ||
		len(result.Deleted) != 1 || result.Deleted[0].Path != backups[0] {
		t.Fatalf("unexpected prune: %+v", result)
	}
	assertRetentionPath(t, dir, true)
	assertRetentionPath(t, sentinel, true)
}
