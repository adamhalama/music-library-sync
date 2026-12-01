package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
)

func TestRekordboxVerifiedWritesSucceedDespiteBackupRemoveError(t *testing.T) {
	for _, mode := range []string{"playlist", "folder", "import"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			root, db, backups := appRetentionFixture(t)
			remove := func(root *os.Root, name string) error {
				if name == filepath.Base(backups[1]) {
					return errors.New("remove denied")
				}
				if name != filepath.Base(backups[0]) {
					t.Fatalf("unexpected deletion target: %q", name)
				}
				return root.RemoveAll(name)
			}
			var prune *playlistsync.BackupPruneResult
			if mode == "import" {
				u, _, req := sourceRetentionFixture(t, root, db)
				u.RemoveBackup = remove
				plan, err := u.Plan(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				result, err := u.Apply(ctx, req, plan)
				if err != nil || !result.Applied {
					t.Fatalf("write must still succeed: %+v, %v", result, err)
				}
				prune = result.BackupPrune
			} else {
				u, _, req := playlistRetentionFixture(t, root, db, mode == "folder")
				u.RemoveBackup = remove
				result, err := u.Apply(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				prune = result.BackupPrune
			}
			if prune == nil || len(prune.Warnings) != 1 || !strings.Contains(prune.Warnings[0], "remove denied") ||
				len(prune.Deleted) != 1 || prune.Deleted[0].Path != backups[0] {
				t.Fatalf("unexpected prune: %+v", prune)
			}
			assertAppBackupPath(t, backups[0], false)
			for _, path := range backups[1:] {
				assertAppBackupPath(t, path, true)
			}
		})
	}
}
