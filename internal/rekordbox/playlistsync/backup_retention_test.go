package playlistsync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

func TestBackupRetentionOrdersByNameAndMeasuresRemovedFiles(t *testing.T) {
	root, db, backups := retentionFixture(t, 7)
	nested := filepath.Join(backups[0], "nested")
	makeRetentionDir(t, nested)
	writeRetentionFile(t, filepath.Join(nested, "data"), "abc")
	writeRetentionFile(t, filepath.Join(backups[1], "data"), "12345")
	outside := filepath.Join(db, "master.db")
	writeRetentionFile(t, outside, strings.Repeat("x", 1024))
	link := filepath.Join(backups[0], "external-link")
	makeRetentionLink(t, outside, link)
	makeRetentionLink(t, filepath.Join(db, "missing"), filepath.Join(db, "dangling"))
	for i, path := range backups {
		mtime := time.Unix(int64(len(backups)-i), 0)
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	plan := PlanBackupRetention(root, db, backups[6])
	if plan.Warning != "" ||
		!slices.Equal(plan.Keep, []string{backups[6], backups[5], backups[4], backups[3], backups[2]}) ||
		!slices.Equal(plan.Delete, []string{backups[1], backups[0]}) {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	for _, path := range backups {
		assertRetentionPath(t, path, true)
	}
	result := PruneBackups(t.Context(), root, db, backups[6], nil)
	if result.Kept != 5 || len(result.Warnings) != 0 || len(result.Deleted) != 2 {
		t.Fatalf("unexpected prune: %+v", result)
	}
	for i, want := range []int64{5, 3 + int64(len(outside))} {
		deleted := result.Deleted[i]
		if deleted.Path != backups[1-i] || deleted.BytesFreed == nil || *deleted.BytesFreed != want {
			t.Fatalf("unexpected deletion: %+v, want %d bytes", deleted, want)
		}
	}
	if result.BytesFreed == nil || *result.BytesFreed != 8+int64(len(outside)) {
		t.Fatalf("unexpected byte total: %+v", result)
	}
	for i, path := range backups {
		assertRetentionPath(t, path, i >= 2)
	}
	assertRetentionPath(t, outside, true)
}

func TestBackupRetentionKeepsSmallSetsAndRefusesClockSkew(t *testing.T) {
	for _, tc := range []struct {
		count, newest int
		warning       bool
	}{
		{1, 0, false},
		{5, 4, false},
		{7, 2, false}, // The current backup can be the fifth-newest.
		{7, 1, true},
	} {
		t.Run(fmt.Sprintf("%d_with_current_%d", tc.count, tc.newest+1), func(t *testing.T) {
			root, db, backups := retentionFixture(t, tc.count)
			current := backups[tc.newest]
			plan := PlanBackupRetention(root, db, current)
			wantKept := min(tc.count, 5)
			if tc.warning {
				wantKept = tc.count
			}
			if (plan.Warning != "") != tc.warning || len(plan.Keep) != wantKept || !slices.Contains(plan.Keep, current) || len(plan.Delete) != tc.count-wantKept {
				t.Fatalf("unexpected plan: %+v", plan)
			}
			result := PruneBackups(t.Context(), root, db, current, nil)
			if (len(result.Warnings) != 0) != tc.warning || len(result.Deleted) != tc.count-wantKept {
				t.Fatalf("unexpected prune: %+v", result)
			}
			if tc.warning && !strings.Contains(result.Warnings[0], "outside the newest 5") {
				t.Fatalf("unexpected clock skew warning: %v", result.Warnings)
			}
			for i, path := range backups {
				assertRetentionPath(t, path, i >= tc.count-wantKept)
			}
		})
	}
}

func TestBackupRetentionIgnoresNearMissesFilesSymlinksAndNestedEntries(t *testing.T) {
	root, db, backups := retentionFixture(t, 7)
	var ignored []string
	for _, name := range []string{
		"rekordbox-dir-before-playlist-sync-20260101-120000-old",
		"rekordbox-dir-before-playlist-sync-20260101-120000 copy",
		"rekordbox-dir-before-playlist-sync-20261301-120000",
		"rekordbox-dir-before-playlist-sync-20260230-120000",
		"rekordbox-dir-before-playlist-sync-20260101-240000",
		"rekordbox-dir-before-playlist-sync-2026011-120000",
		"rekordbox-dir-before-playlist-sync-20260101-12000",
		"rekordbox-dir-before-playlist-sync-202601010-120000",
		"rekordbox-dir-before-playlist-sync-20260101-1200000",
		" rekordbox-dir-before-playlist-sync-20260101-120000",
		"rekordbox-dir-before-playlist-sync-20260101-120000 ",
		"rekordbox-dir-before-playlist-sync-20260101-120000\n",
		"rekordbox-dir-clean-backup-20260101-120000",
		"rekordbox-dir-before-wal-checkpoint-20260101-120000",
		"rekordbox-dir-before-other-playlist-20260101-120000",
	} {
		path := filepath.Join(root, name)
		makeRetentionDir(t, path)
		ignored = append(ignored, path)
	}
	for _, name := range []string{
		"rekordbox-dir-before-playlist-sync-20260109-120000",
		"rekordbox_bak_20260101.zip",
		"export.xml",
	} {
		path := filepath.Join(root, name)
		writeRetentionFile(t, path, "untouched")
		ignored = append(ignored, path)
	}
	nested := filepath.Join(ignored[0], "rekordbox-dir-before-playlist-sync-20260110-120000")
	makeRetentionDir(t, nested)
	for i, target := range []string{db, ignored[0]} {
		link := filepath.Join(root, fmt.Sprintf("rekordbox-dir-before-playlist-sync-20260101-11000%d", i))
		makeRetentionLink(t, target, link)
		writeRetentionFile(t, filepath.Join(target, "sentinel"), "untouched")
		ignored = append(ignored, link)
	}

	plan := PlanBackupRetention(root, db, backups[6])
	if plan.Warning != "" || len(plan.Ignored) != len(ignored) {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	for _, path := range ignored {
		if !slices.ContainsFunc(plan.Ignored, func(entry IgnoredBackup) bool {
			return entry.Path == path && entry.Reason != ""
		}) {
			t.Errorf("no skip reason for %q", path)
		}
	}
	result := PruneBackups(t.Context(), root, db, backups[6], nil)
	if len(result.Deleted) != 2 || len(result.Warnings) != 0 {
		t.Fatalf("unexpected prune: %+v", result)
	}
	for _, path := range append(ignored, nested) {
		assertRetentionPath(t, path, true)
	}
	for _, target := range []string{db, ignored[0]} {
		data, err := os.ReadFile(filepath.Join(target, "sentinel"))
		if err != nil || string(data) != "untouched" {
			t.Errorf("symlink target changed in %q: %q, %v", target, data, err)
		}
	}
}

func TestBackupRetentionRootGuards(t *testing.T) {
	root, db, _ := retentionFixture(t, 0)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "nested")
	makeRetentionDir(t, nested)
	rootLink := filepath.Join(filepath.Dir(root), "root-link")
	makeRetentionLink(t, root, rootLink)
	dbAlias := filepath.Join(filepath.Dir(root), "live-link")
	makeRetentionLink(t, root, dbAlias)
	parentAlias := filepath.Join(t.TempDir(), "parent-link")
	makeRetentionLink(t, filepath.Dir(root), parentAlias)
	aliasRoot := filepath.Join(parentAlias, filepath.Base(root))
	nestedAlias := filepath.Join(t.TempDir(), "nested-link")
	makeRetentionLink(t, nested, nestedAlias)
	for _, tc := range []struct{ name, root, db, warning string }{
		{"empty", "", db, "must both be set"},
		{"whitespace", " \t\n", db, "must both be set"},
		{"filesystem_root", "/private/..", db, "filesystem root"},
		{"home", home, db, "home directory"},
		{"same_directory", root, root + "/.", "overlaps"},
		{"live_inside_root", root, nested, "overlaps"},
		{"root_inside_live", nested, root, "overlaps"},
		{"root_symlink", rootLink + "/", db, "not a real directory"},
		{"resolved_live_directory", root, dbAlias, "overlaps"},
		{"resolved_live_inside_root", root, filepath.Join(dbAlias, "nested"), "overlaps"},
		{"resolved_root_inside_live", filepath.Join(dbAlias, "nested"), root, "overlaps"},
		{"resolved_root_equals_live", aliasRoot, root, "overlaps"},
		{"resolved_live_with_dot_dot", root, nestedAlias + "/..", "overlaps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Check the guard alone so a regression cannot enumerate or delete from home or /.
			if _, _, err := checkBackupRoot(tc.root, tc.db); err == nil || !strings.Contains(err.Error(), tc.warning) {
				t.Fatalf("expected refusal containing %q, got %v", tc.warning, err)
			}
		})
	}
	t.Run("resolved_home", func(t *testing.T) {
		t.Setenv("HOME", aliasRoot)
		if _, _, err := checkBackupRoot(root, db); err == nil || !strings.Contains(err.Error(), "home directory") {
			t.Fatalf("expected resolved home refusal, got %v", err)
		}
	})
	t.Run("case_alias_of_live", func(t *testing.T) {
		upper := filepath.Join(filepath.Dir(root), strings.ToUpper(filepath.Base(root)))
		if _, err := os.Stat(upper); os.IsNotExist(err) {
			t.Skip("filesystem is case-sensitive")
		} else if err != nil {
			t.Fatal(err)
		}
		if _, _, err := checkBackupRoot(root, upper); err == nil || !strings.Contains(err.Error(), "overlaps") {
			t.Fatalf("expected live directory refusal, got %v", err)
		}
	})
	t.Run("parent_symlink_and_sibling_prefix", func(t *testing.T) {
		sibling := root + "-live"
		makeRetentionDir(t, sibling)
		if _, _, err := checkBackupRoot(aliasRoot, sibling); err != nil {
			t.Fatalf("expected backup root with a symlinked parent to be accepted: %v", err)
		}
	})
}

func TestBackupRetentionRefusesExpandedBareHomeRoot(t *testing.T) {
	root, db, backups := retentionFixture(t, 6)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", root)
	} else {
		t.Setenv("HOME", root)
	}
	backupRoot, err := config.ExpandPath("~")
	if err != nil {
		t.Fatal(err)
	}
	plan := PlanBackupRetention(backupRoot, db, backups[5])
	if len(plan.Delete) != 0 || !strings.Contains(plan.Warning, "home directory") {
		t.Fatalf("expected home guard, got %+v", plan)
	}
}

func TestBackupRetentionRefusesInvalidCurrentBackup(t *testing.T) {
	root, db, backups := retentionFixture(t, 7)
	name := "rekordbox-dir-before-playlist-sync-20260108-120000"
	nested := filepath.Join(root, "container", name)
	outside := filepath.Join(db, name)
	nearMiss := filepath.Join(root, name+"-old")
	for _, path := range []string{nested, outside, nearMiss} {
		makeRetentionDir(t, path)
	}
	file := filepath.Join(root, name)
	writeRetentionFile(t, file, "not a backup")
	link := filepath.Join(root, "rekordbox-dir-before-playlist-sync-20260109-120000")
	makeRetentionLink(t, outside, link)
	for _, path := range []string{"", nested, outside, nearMiss, file, link, filepath.Join(root, "rekordbox-dir-before-playlist-sync-20260110-120000")} {
		result := PruneBackups(t.Context(), root, db, path, func(_ *os.Root, name string) error {
			t.Fatalf("remove called for %q with invalid current backup", name)
			return nil
		})
		if len(result.Warnings) != 1 || len(result.Deleted) != 0 {
			t.Fatalf("current backup %q: unexpected prune %+v", path, result)
		}
	}
	for _, path := range backups {
		assertRetentionPath(t, path, true)
	}
}

func TestBackupPruneSkipsReplacedTarget(t *testing.T) {
	for _, replacement := range []string{"symlink", "file", "directory", "missing"} {
		t.Run(replacement, func(t *testing.T) {
			root, db, backups := retentionFixture(t, 7)
			moved := filepath.Join(root, "moved")
			sentinel := filepath.Join(db, "master.db")
			writeRetentionFile(t, sentinel, "untouched")
			result := PruneBackups(t.Context(), root, db, backups[6], func(root *os.Root, name string) error {
				if name != filepath.Base(backups[1]) {
					t.Fatalf("attempted to remove changed target %q", name)
				}
				// Keep the original inode alive so it cannot be reused.
				if err := os.Rename(backups[0], moved); err != nil {
					t.Fatal(err)
				}
				switch replacement {
				case "symlink":
					makeRetentionLink(t, db, backups[0])
				case "file":
					writeRetentionFile(t, backups[0], "unrelated")
				case "directory":
					makeRetentionDir(t, backups[0])
				}
				return root.RemoveAll(name)
			})
			if len(result.Deleted) != 1 || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], backups[0]) {
				t.Fatalf("unexpected prune: %+v", result)
			}
			assertRetentionPath(t, backups[0], replacement != "missing")
			assertRetentionPath(t, moved, true)
			assertRetentionPath(t, sentinel, true)
		})
	}
}

func TestBackupPruneDoesNotFollowSymlinkSwappedInBeforeRemoval(t *testing.T) {
	root, db, backups := retentionFixture(t, 6)
	sentinel := filepath.Join(db, "master.db")
	writeRetentionFile(t, sentinel, "untouched")
	moved := backups[0] + "-moved"
	called := false
	result := PruneBackups(t.Context(), root, db, backups[5], func(root *os.Root, name string) error {
		called = true
		if name != filepath.Base(backups[0]) {
			t.Fatalf("unexpected removal target %q", name)
		}
		// Make the swap after the final identity check and before filesystem removal.
		if err := os.Rename(backups[0], moved); err != nil {
			t.Fatal(err)
		}
		makeRetentionLink(t, db, backups[0])
		return root.RemoveAll(name)
	})
	if !called || len(result.Deleted) != 1 || len(result.Warnings) != 0 {
		t.Fatalf("unexpected prune: %+v", result)
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "untouched" {
		t.Fatalf("outside directory changed: %q, %v", data, err)
	}
	assertRetentionPath(t, backups[0], false)
	assertRetentionPath(t, moved, true)
}

func TestBackupPruneRefusesRootSwappedAfterSelection(t *testing.T) {
	root, db, backups := retentionFixture(t, 7)
	plan := PlanBackupRetention(root, db, backups[6])
	if plan.Warning != "" || len(plan.Delete) != 2 {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	moved := root + "-moved"
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	makeRetentionDir(t, root)
	for _, path := range backups {
		// Keep every child's identity the same so the root identity must catch the swap.
		if err := os.Rename(filepath.Join(moved, filepath.Base(path)), path); err != nil {
			t.Fatal(err)
		}
	}
	result := plan.prune(t.Context(), db, nil)
	wantWarning := fmt.Sprintf("Backup cleanup stopped: backup root %q is no longer the expected directory", root)
	if len(result.Deleted) != 0 || !slices.Equal(result.Warnings, []string{wantWarning}) {
		t.Fatalf("unexpected prune: %+v", result)
	}
	for _, path := range backups {
		assertRetentionPath(t, path, true)
	}
}

func TestBackupPruneStopsIfRootOrCurrentBackupChanges(t *testing.T) {
	for _, replacement := range []string{"root", "current_backup"} {
		t.Run(replacement, func(t *testing.T) {
			root, db, backups := retentionFixture(t, 7)
			trap := filepath.Join(db, filepath.Base(backups[0]))
			makeRetentionDir(t, trap)
			result := PruneBackups(t.Context(), root, db, backups[6], func(handle *os.Root, name string) error {
				if name != filepath.Base(backups[1]) {
					t.Fatalf("unexpected removal after %s changed: %s", replacement, name)
				}
				if err := handle.RemoveAll(name); err != nil {
					return err
				}
				if replacement == "root" {
					if err := os.Rename(root, root+"-moved"); err != nil {
						t.Fatal(err)
					}
					makeRetentionLink(t, db, root)
				} else if err := os.Rename(backups[6], backups[6]+"-moved"); err != nil {
					t.Fatal(err)
				}
				return nil
			})
			if len(result.Deleted) != 1 || len(result.Warnings) != 1 {
				t.Fatalf("unexpected prune: %+v", result)
			}
			assertRetentionPath(t, trap, true)
			if replacement == "root" {
				assertRetentionPath(t, filepath.Join(root+"-moved", filepath.Base(backups[0])), true)
			} else {
				assertRetentionPath(t, backups[0], true)
			}
		})
	}
}

func TestBackupPruneContinuesAfterRemoveError(t *testing.T) {
	root, db, backups := retentionFixture(t, 7)
	result := PruneBackups(t.Context(), root, db, backups[6], func(root *os.Root, name string) error {
		if name == filepath.Base(backups[1]) {
			return errors.New("remove denied")
		}
		return root.RemoveAll(name)
	})
	if len(result.Deleted) != 1 || result.Deleted[0].Path != backups[0] ||
		len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "remove denied") {
		t.Fatalf("unexpected prune: %+v", result)
	}
	assertRetentionPath(t, backups[1], true)
	assertRetentionPath(t, backups[0], false)
}

func TestBackupPruneStopsOnCancellationBetweenRemovals(t *testing.T) {
	root, db, backups := retentionFixture(t, 7)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := PruneBackups(ctx, root, db, backups[6], func(root *os.Root, name string) error {
		if name != filepath.Base(backups[1]) {
			t.Fatalf("attempted to remove %q after cancellation", name)
		}
		err := root.RemoveAll(name)
		cancel()
		return err
	})
	if len(result.Deleted) != 1 || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "context canceled") {
		t.Fatalf("unexpected prune: %+v", result)
	}
	assertRetentionPath(t, backups[0], true)
	assertRetentionPath(t, backups[1], false)
}

func TestBackupPruneStopsIfLiveDirectoryMovesUnderRoot(t *testing.T) {
	for _, tc := range []struct {
		name, warning string
		symlink       bool
	}{
		{"original_path_is_symlink", "overlaps", true},
		{"original_path_disappears", "resolve live Rekordbox directory", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, db, backups := retentionFixture(t, 7)
			newDB := filepath.Join(backups[0], "live")
			result := PruneBackups(t.Context(), root, db, backups[6], func(root *os.Root, name string) error {
				if name != filepath.Base(backups[1]) {
					t.Fatalf("attempted to remove %q after the live directory moved", name)
				}
				if err := root.RemoveAll(name); err != nil {
					return err
				}
				if err := os.Rename(db, newDB); err != nil {
					return err
				}
				if tc.symlink {
					makeRetentionLink(t, newDB, db)
				}
				return nil
			})
			if len(result.Deleted) != 1 || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], tc.warning) {
				t.Fatalf("unexpected prune: %+v", result)
			}
			assertRetentionPath(t, newDB, true)
		})
	}
}

func TestBackupPruneRefusesLiveSymlinksOverlappingBackupRoot(t *testing.T) {
	for _, name := range []string{"master.db", "share", "backup-root", "backup-parent", "nested", "intermediate", "linked-directory", "intermediate-parent", "dangling-in-backup"} {
		t.Run(name, func(t *testing.T) {
			root, db, backups := retentionFixture(t, 6)
			var target string
			link := filepath.Join(db, name)
			targetExists := true
			switch name {
			case "master.db":
				target = filepath.Join(backups[0], name)
				writeRetentionFile(t, target, "live data")
			case "share":
				target = filepath.Join(backups[0], name)
				makeRetentionDir(t, target)
			case "backup-root":
				target = root
			case "backup-parent":
				target = filepath.Dir(root)
			case "nested":
				dir := filepath.Join(db, "share")
				makeRetentionDir(t, dir)
				link = filepath.Join(dir, name)
				target = filepath.Join(backups[0], "data")
				writeRetentionFile(t, target, "live data")
			case "intermediate":
				target = filepath.Join(backups[0], "forward")
				outside := filepath.Join(filepath.Dir(root), "data")
				writeRetentionFile(t, outside, "live data")
				makeRetentionLink(t, outside, target)
			case "linked-directory":
				target = filepath.Join(filepath.Dir(root), "external")
				makeRetentionDir(t, target)
				makeRetentionLink(t, backups[0], filepath.Join(target, "inside"))
			case "intermediate-parent":
				target = filepath.Join(filepath.Dir(root), "forward")
				makeRetentionLink(t, db, target)
			case "dangling-in-backup":
				target = filepath.Join(backups[0], "missing")
				targetExists = false
			}
			plan := PlanBackupRetention(root, db, backups[5])
			if plan.Warning != "" || !slices.Equal(plan.Delete, backups[:1]) {
				t.Fatalf("expected old backup to be eligible before symlinking: %+v", plan)
			}
			makeRetentionLink(t, target, link)

			for phase, result := range map[string]*BackupPruneResult{
				"selection": PruneBackups(t.Context(), root, db, backups[5], nil),
				"recheck":   plan.prune(t.Context(), db, nil),
			} {
				if len(result.Deleted) != 0 || len(result.Warnings) != 1 ||
					!strings.Contains(result.Warnings[0], "overlaps the target of live Rekordbox symlink") ||
					!strings.Contains(result.Warnings[0], name) {
					t.Errorf("%s: unexpected prune: %+v", phase, result)
				}
			}
			for _, path := range backups {
				assertRetentionPath(t, path, true)
			}
			assertRetentionPath(t, target, targetExists)
		})
	}
}

func TestBackupRetentionChecksConfiguredLiveLinkHops(t *testing.T) {
	root, db, backups := retentionFixture(t, 6)
	aliases := filepath.Join(filepath.Dir(root), "aliases")
	makeRetentionDir(t, aliases)
	forward := filepath.Join(backups[0], "forward")
	makeRetentionLink(t, db, forward)
	makeRetentionLink(t, "../backups/"+filepath.Base(backups[0])+"/forward", filepath.Join(aliases, "alias"))
	for _, live := range []string{filepath.Join(aliases, "alias"), filepath.Join(aliases, "alias", "child")} {
		plan := PlanBackupRetention(root, live, backups[5])
		if !strings.Contains(plan.Warning, "overlaps") || len(plan.Delete) != 0 {
			t.Fatalf("expected refusal for %q, got %+v", live, plan)
		}
	}
}

func TestBackupRetentionTerminatesLiveLinkCycles(t *testing.T) {
	root, db, backups := retentionFixture(t, 6)
	makeRetentionLink(t, ".", filepath.Join(db, "directory-loop"))
	plan := PlanBackupRetention(root, db, backups[5])
	if plan.Warning != "" || !slices.Equal(plan.Delete, backups[:1]) {
		t.Fatalf("directory cycle prevented selection: %+v", plan)
	}
	makeRetentionLink(t, "second", filepath.Join(db, "first"))
	makeRetentionLink(t, "first", filepath.Join(db, "second"))
	plan = PlanBackupRetention(root, db, backups[5])
	if !strings.Contains(plan.Warning, "too many hops") || len(plan.Delete) != 0 {
		t.Fatalf("expected refusal for unresolvable links: %+v", plan)
	}
}

func TestBackupSizeRejectsMountPointsAndUnknownDevices(t *testing.T) {
	root, _, backups := retentionFixture(t, 1)
	candidate := backups[0]
	nested := filepath.Join(candidate, "nested")
	makeRetentionDir(t, nested)
	writeRetentionFile(t, filepath.Join(nested, "file"), "data")
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, entry string
		deviceKnown bool
	}{
		{"mounted_candidate", filepath.Base(candidate), true},
		{"mounted_directory", "nested", true},
		{"mounted_file", "file", true},
		{"unknown_device", "nested", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deviceID := func(info fs.FileInfo) (uint64, bool) {
				if info.Name() == tc.entry {
					return 2, tc.deviceKnown
				}
				return 1, true
			}
			if size, err := backupSize(candidate, rootInfo, deviceID); size != nil || err != errBackupMountPoint {
				t.Fatalf("expected mount-point refusal, got size %v, error %v", size, err)
			}
		})
	}
}

func TestBackupPruneReportsUnknownSizeWhenWalkFails(t *testing.T) {
	root, db, backups := retentionFixture(t, 7)
	locked := filepath.Join(backups[1], "unreadable")
	makeRetentionDir(t, locked)
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	size, err := backupSize(backups[1], rootInfo, backupDeviceID)
	if err != nil {
		t.Fatal(err)
	}
	if size != nil {
		t.Skip("current user can read directories without permission bits")
	}
	makeRetentionDir(t, filepath.Join(backups[1], "z-mount"))
	deviceID := func(info fs.FileInfo) (uint64, bool) {
		if info.Name() == "z-mount" {
			return 2, true
		}
		return 1, true
	}
	if _, err := backupSize(backups[1], rootInfo, deviceID); err != errBackupMountPoint {
		t.Fatalf("expected mount-point refusal after the read error, got %v", err)
	}
	result := PruneBackups(t.Context(), root, db, backups[6], func(root *os.Root, name string) error {
		if name == filepath.Base(backups[1]) {
			if err := os.Chmod(locked, 0o700); err != nil {
				return err
			}
		}
		return root.RemoveAll(name)
	})
	if len(result.Warnings) != 0 || len(result.Deleted) != 2 || result.Deleted[0].BytesFreed != nil || result.BytesFreed != nil {
		t.Fatalf("unexpected prune: %+v", result)
	}
	assertRetentionPath(t, backups[1], false)
}

func retentionFixture(t *testing.T, count int) (root, db string, backups []string) {
	t.Helper()
	base := t.TempDir()
	root, db = filepath.Join(base, "backups"), filepath.Join(base, "rekordbox")
	makeRetentionDir(t, root)
	makeRetentionDir(t, db)
	for i := 1; i <= count; i++ {
		path := filepath.Join(root, fmt.Sprintf("rekordbox-dir-before-playlist-sync-202601%02d-120000", i))
		makeRetentionDir(t, path)
		backups = append(backups, path)
	}
	return root, db, backups
}

func makeRetentionDir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func makeRetentionLink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func writeRetentionFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertRetentionPath(t *testing.T, path string, exists bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if exists && err != nil || !exists && !os.IsNotExist(err) {
		t.Errorf("path %q, expected exists=%t, Lstat: %v", path, exists, err)
	}
}
