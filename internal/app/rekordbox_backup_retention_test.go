package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/music"
	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
)

func TestRekordboxPlaylistSyncBackupRetention(t *testing.T) {
	for _, mode := range []string{"playlist", "folder"} {
		t.Run(mode, func(t *testing.T) {
			for _, outcome := range []string{"success", "backup_error", "write_error", "verification_error", "closed_check_error", "dry_run", "plan_only", "no_changes"} {
				t.Run(outcome, func(t *testing.T) {
					ctx := context.Background()
					root, db, backups := appRetentionFixture(t)
					u, rb, req := playlistRetentionFixture(t, root, db, mode == "folder")
					var wantErr string
					switch outcome {
					case "backup_error":
						wantErr = "backup failed"
						u.CreateBackup = func(context.Context, string, string, time.Time) (string, error) {
							return "", errors.New(wantErr)
						}
					case "write_error":
						wantErr = "write failed"
						rb.writeErr = errors.New(wantErr)
					case "verification_error":
						wantErr = "post-apply verification failed"
						rb.applyResp.FinalContentIDs = []string{"wrong-content"}
						if mode == "folder" {
							rb.batchResp.Responses[0] = rb.applyResp
						}
					case "closed_check_error":
						wantErr = "library is open"
						u.CheckClosed = func(context.Context, string) error { return errors.New(wantErr) }
					case "dry_run":
						req.DryRun = true
					case "plan_only":
						if _, err := u.Plan(ctx, RekordboxPlaylistSyncPlanRequest{
							Config: req.Config,
							Options: playlistsync.Options{
								RekordboxDBDir: db, BackupDir: root, MusicPlaylist: "Favourites", RekordboxPlaylist: "fav_imports",
							},
						}); err != nil {
							t.Fatal(err)
						}
						assertAppBackups(t, backups, false, false)
						return
					case "no_changes":
						req.Plan.Preconditions.ExpectedCurrentContentIDs = req.Plan.FinalContentIDs
						if mode == "folder" {
							req.Plan.Operations[0].Preconditions.ExpectedCurrentContentIDs = req.Plan.FinalContentIDs
						}
						rb.inspect.Playlists[0].ContentIDs = req.Plan.FinalContentIDs
						if err := playlistsync.SignPlan(&req.Plan); err != nil {
							t.Fatal(err)
						}
					}
					rb.beforeWrite = func() { assertAppBackups(t, backups, true, false) }
					result, err := u.Apply(ctx, req)
					assertAppRetentionError(t, err, wantErr)
					wrote := outcome == "success" || outcome == "verification_error" || outcome == "write_error" || outcome == "no_changes"
					assertAppBackups(t, backups, wrote, outcome == "success")
					if (rb.applyCalls+rb.batchCalls > 0) != wrote {
						t.Fatalf("unexpected write calls: playlist=%d batch=%d", rb.applyCalls, rb.batchCalls)
					}
					if outcome == "success" && result.BackupPath != backups[6] {
						t.Fatalf("unexpected backup path %q", result.BackupPath)
					}
				})
			}
		})
	}
}

func TestRekordboxSourceImportBackupRetention(t *testing.T) {
	for _, outcome := range []string{"success", "backup_error", "write_error", "verification_error", "closed_check_error", "dry_run", "plan_only", "no_changes"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			root, db, backups := appRetentionFixture(t)
			u, rb, req := sourceRetentionFixture(t, root, db)
			plan, err := u.Plan(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			assertAppBackups(t, backups, false, false)
			var wantErr string
			switch outcome {
			case "backup_error":
				wantErr = "backup failed"
				u.CreateBackup = func(context.Context, string, string, time.Time) (string, error) {
					return "", errors.New(wantErr)
				}
			case "write_error":
				wantErr = "write failed"
				rb.writeErr = errors.New(wantErr)
			case "verification_error":
				wantErr = "post-apply verification failed"
				rb.tamperAt = 1
			case "closed_check_error":
				wantErr = "library is open"
				u.CheckClosed = func(context.Context, string) error { return errors.New(wantErr) }
			case "dry_run":
				req.DryRun = true
			case "plan_only":
				return
			case "no_changes":
				plan.Rows = nil
			}
			rb.beforeWrite = func() { assertAppBackups(t, backups, true, false) }
			result, err := u.Apply(ctx, req, plan)
			assertAppRetentionError(t, err, wantErr)
			wrote := outcome == "success" || outcome == "verification_error" || outcome == "write_error"
			assertAppBackups(t, backups, wrote, outcome == "success")
			if result.Applied != (outcome == "success") {
				t.Fatalf("unexpected applied state: %t", result.Applied)
			}
		})
	}
}

type retentionPlaylistBridge struct {
	fakeRekordboxBridge
	beforeWrite func()
	writeErr    error
}

func (f *retentionPlaylistBridge) Apply(ctx context.Context, req bridge.ApplyRequest) (bridge.ApplyResponse, error) {
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	resp, _ := f.fakeRekordboxBridge.Apply(ctx, req)
	return resp, f.writeErr
}

func (f *retentionPlaylistBridge) ApplyBatch(ctx context.Context, req bridge.ApplyBatchRequest) (bridge.ApplyBatchResponse, error) {
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	resp, _ := f.fakeRekordboxBridge.ApplyBatch(ctx, req)
	return resp, f.writeErr
}

func playlistRetentionFixture(t *testing.T, root, db string, folder bool) (RekordboxPlaylistSyncUseCase, *retentionPlaylistBridge, RekordboxPlaylistSyncApplyRequest) {
	t.Helper()
	plan := testRekordboxApplyPlan(t)
	plan.RekordboxDBDir, plan.BackupDir = db, root
	rb := &retentionPlaylistBridge{fakeRekordboxBridge: fakeRekordboxBridge{
		inspect: bridge.InspectResponse{
			Playlists: []bridge.Playlist{{ID: plan.RekordboxPlaylist.ID, Name: plan.RekordboxPlaylist.Name}},
			Contents:  []bridge.Content{{ID: "content-1", Title: "Track", FolderPath: "/Music/Track.mp3"}},
		},
		applyResp: bridge.ApplyResponse{FinalContentIDs: plan.FinalContentIDs},
	}}
	// The same fake supplies the single-playlist plan-only check for both fixtures.
	if folder {
		plan.Version = playlistsync.PlanVersionFolder
		plan.RekordboxFolder = playlistsync.PlanRekordboxFolder{ID: "folder", Name: "Folder"}
		op := playlistsync.PlanOperation{
			RekordboxPlaylist: plan.RekordboxPlaylist, Summary: plan.Summary,
			Preconditions: plan.Preconditions, FinalContentIDs: plan.FinalContentIDs,
		}
		op.Preconditions.TargetParentID = "folder"
		plan.Operations = []playlistsync.PlanOperation{op}
		rb.inspect.Playlists[0].ParentID = "folder"
		rb.inspect.Playlists = append(rb.inspect.Playlists, bridge.Playlist{ID: "folder", Name: "Folder", Attribute: 1})
		rb.batchResp = bridge.ApplyBatchResponse{Responses: []bridge.ApplyResponse{rb.applyResp}}
	}
	if err := playlistsync.SignPlan(&plan); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Defaults.StateDir = filepath.Join(filepath.Dir(root), "state")
	u := RekordboxPlaylistSyncUseCase{
		Bridge:      rb,
		CheckClosed: func(context.Context, string) error { return nil },
		Now:         appRetentionTime,
		MusicReader: fakeRekordboxMusicReader{
			playlists: []music.Playlist{{Name: "Favourites"}},
			playlist:  music.Playlist{Name: "Favourites"},
			tracks:    []music.Track{{Index: 1, Title: "Track", Path: "/Music/Track.mp3"}},
		},
	}
	return u, rb, RekordboxPlaylistSyncApplyRequest{Config: cfg, Plan: plan, BackupDir: root}
}

type retentionImportBridge struct {
	*fakeSourceImportBridge
	beforeWrite func()
	writeErr    error
}

func (f *retentionImportBridge) SourceImportApply(ctx context.Context, req bridge.SourceImportApplyRequest) (bridge.SourceImportApplyResponse, error) {
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	if f.writeErr != nil {
		return bridge.SourceImportApplyResponse{}, f.writeErr
	}
	return f.fakeSourceImportBridge.SourceImportApply(ctx, req)
}

func sourceRetentionFixture(t *testing.T, root, db string) (RekordboxSourceImportUseCase, *retentionImportBridge, RekordboxSourceImportRequest) {
	t.Helper()
	u, fake, _, req := sourceImportFixture(t)
	rb := &retentionImportBridge{fakeSourceImportBridge: fake}
	u.Bridge, u.Now, u.CreateBackup = rb, appRetentionTime, nil
	req.DBDir, req.BackupDir = db, root
	return u, rb, req
}

func appRetentionTime() time.Time {
	return time.Date(2026, 1, 7, 12, 0, 0, 0, time.UTC)
}

func appRetentionFixture(t *testing.T) (root, db string, backups []string) {
	t.Helper()
	base := t.TempDir()
	root, db = filepath.Join(base, "backups"), filepath.Join(base, "library")
	if err := os.Mkdir(db, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(db, "master.db"), []byte("fake library"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 7; i++ {
		path := filepath.Join(root, fmt.Sprintf("rekordbox-dir-before-playlist-sync-202601%02d-120000", i))
		if i < 7 {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		backups = append(backups, path)
	}
	return root, db, backups
}

func assertAppBackups(t *testing.T, backups []string, created, pruned bool) {
	t.Helper()
	for i, path := range backups[:6] {
		assertAppBackupPath(t, path, !pruned || i >= 2)
	}
	assertAppBackupPath(t, backups[6], created)
}

func assertAppBackupPath(t *testing.T, path string, exists bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if exists && err != nil || !exists && !os.IsNotExist(err) {
		t.Errorf("backup %q, expected exists=%t, Lstat: %v", path, exists, err)
	}
}

func assertAppRetentionError(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
		t.Fatalf("unexpected apply error: %v, want %q", err, want)
	}
}
