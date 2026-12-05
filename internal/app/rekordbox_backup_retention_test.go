package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
	"github.com/jaa/update-downloads/internal/rekordbox/pyruntime"
)

type retentionFixture struct {
	live, root string
	names      []string
	now        time.Time
}

func prepareRetention(t *testing.T, live, root string) retentionFixture {
	t.Helper()
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "master.db"), []byte("tiny library"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := retentionFixture{live: live, root: root}
	for day := 1; day <= 7; day++ {
		f.now = time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC)
		name := "rekordbox-dir-before-playlist-sync-" + f.now.Format("20060102-150405")
		f.names = append(f.names, name)
		if day < 7 {
			if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	return f
}

func (f retentionFixture) check(t *testing.T, removed int, newMade bool) {
	t.Helper()
	entries, err := os.ReadDir(f.root)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	end := 6
	if newMade {
		end++
	}
	if want := f.names[removed:end]; !slices.Equal(names, want) {
		t.Fatalf("got backups %v, want %v", names, want)
	}
}

func failTestBackup(context.Context, string, string, time.Time) (string, error) {
	return "", errors.New("backup failed")
}

func checkRetentionError(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
		t.Fatalf("got error %v, want %q", err, want)
	}
}

func TestPlaylistSyncBackupRetention(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	for _, kind := range []string{"playlist", "folder"} {
		t.Run(kind, func(t *testing.T) {
			for _, tc := range []struct {
				name, wantErr string
				removed       int
				newMade       bool
			}{
				{"success", "", 2, true},
				{"unchanged order", "", 2, true},
				{"backup error", "backup failed", 0, false},
				{"write error", "write failed", 0, true},
				{"verification error", "post-apply verification failed", 0, true},
				{"delete warning", "", 1, true},
				{"closed check", "library open", 0, false},
				{"dry run", "", 0, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					root := t.TempDir()
					f := prepareRetention(t, filepath.Join(root, "library"), filepath.Join(root, "backups"))
					plan := testRekordboxApplyPlan(t)
					plan.RekordboxDBDir, plan.BackupDir = f.live, f.root
					target := bridge.Playlist{ID: plan.RekordboxPlaylist.ID, Name: plan.RekordboxPlaylist.Name}
					if tc.name == "unchanged order" {
						target.ContentIDs = plan.FinalContentIDs
						plan.Preconditions.ExpectedCurrentContentIDs = plan.FinalContentIDs
						plan.Summary.WillAdd = 0
						plan.Summary.WillKeep = 1
					}
					b := &fakeRekordboxBridge{
						inspect: bridge.InspectResponse{Playlists: []bridge.Playlist{target}, Contents: []bridge.Content{
							{ID: "content-1", Title: "Track", FolderPath: plan.Rows[0].Path},
						}},
						applyResp: bridge.ApplyResponse{FinalContentIDs: plan.FinalContentIDs},
					}
					u := RekordboxPlaylistSyncUseCase{Bridge: b, Now: func() time.Time { return f.now }, CheckClosed: func(context.Context, string) error { return nil }}
					switch tc.name {
					case "backup error":
						u.CreateBackup = failTestBackup
					case "write error":
						b.applyErr = errors.New("write failed")
					case "verification error":
						b.applyResp.FinalContentIDs = nil
					case "delete warning":
						if os.Geteuid() <= 0 {
							t.Skip("requires Unix permissions and a non-root user")
						}
						locked := filepath.Join(f.root, f.names[1])
						if err := os.WriteFile(filepath.Join(locked, "data"), []byte("tiny"), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Chmod(locked, 0o500); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
					case "closed check":
						u.CheckClosed = func(context.Context, string) error { return errors.New("library open") }
					}
					if kind == "folder" {
						plan.Version = playlistsync.PlanVersionFolder
						plan.RekordboxFolder = playlistsync.PlanRekordboxFolder{ID: "folder", Name: "Folder"}
						b.inspect.Playlists[0].ParentID = "folder"
						b.inspect.Playlists = append(b.inspect.Playlists, bridge.Playlist{ID: "folder", Name: "Folder", Attribute: 1})
						op := playlistsync.PlanOperation{RekordboxPlaylist: plan.RekordboxPlaylist, Preconditions: plan.Preconditions, FinalContentIDs: plan.FinalContentIDs, Summary: plan.Summary}
						op.Preconditions.TargetParentID = "folder"
						plan.Operations = []playlistsync.PlanOperation{op}
						b.batchResp.Responses = []bridge.ApplyResponse{b.applyResp}
					}
					if err := playlistsync.SignPlan(&plan); err != nil {
						t.Fatal(err)
					}
					_, err := u.Apply(ctx, RekordboxPlaylistSyncApplyRequest{Config: config.DefaultConfig(), Plan: plan, DryRun: tc.name == "dry run"})
					checkRetentionError(t, err, tc.wantErr)
					f.check(t, tc.removed, tc.newMade)
				})
			}
		})
	}
}

func TestPlaylistSyncRejectsBackupDirThatExpandsToEmpty(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("UDL_TEST_EMPTY_BACKUP_DIR", "")
	plan := testRekordboxApplyPlan(t)
	plan.RekordboxDBDir = t.TempDir()
	plan.BackupDir = "$UDL_TEST_EMPTY_BACKUP_DIR"
	if err := playlistsync.SignPlan(&plan); err != nil {
		t.Fatal(err)
	}
	u := RekordboxPlaylistSyncUseCase{
		EnsureRuntime: func(context.Context, pyruntime.Request) (pyruntime.Runtime, error) {
			t.Fatal("reached runtime setup with an invalid backup directory")
			return pyruntime.Runtime{}, nil
		},
	}
	_, err := u.Apply(context.Background(), RekordboxPlaylistSyncApplyRequest{Config: config.DefaultConfig(), Plan: plan})
	checkRetentionError(t, err, "resolve plan backup dir: path \"$UDL_TEST_EMPTY_BACKUP_DIR\" expands to an empty string")
}

func TestSourceImportBackupRetention(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	for _, tc := range []struct {
		name, wantErr string
		removed       int
		newMade       bool
	}{
		{"success", "", 2, true},
		{"analysis success", "", 2, true},
		{"analysis error", "analysis failed", 0, true},
		{"failed analysis track", "", 0, true},
		{"backup error", "backup failed", 0, false},
		{"write error", "write failed", 0, true},
		{"verification error", "post-apply verification failed", 0, true},
		{"closed check after backup", "library open", 0, true},
		{"dry run", "", 0, false},
		{"no changes", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, b, _, req := sourceImportFixture(t)
			f := prepareRetention(t, req.DBDir, req.BackupDir)
			u.Now = func() time.Time { return f.now }
			u.CreateBackup = nil
			req.DryRun = tc.name == "dry run"
			switch tc.name {
			case "backup error":
				u.CreateBackup = failTestBackup
			case "write error":
				b.applyErr = errors.New("write failed")
			case "verification error":
				b.tamperAt = 1
			case "closed check after backup":
				u.CheckClosed = func(context.Context, string) error {
					if _, err := os.Stat(filepath.Join(f.root, f.names[6])); err == nil {
						return errors.New("library open")
					}
					return nil
				}
			case "analysis success", "analysis error", "failed analysis track":
				req.Analyse = true
				var err error
				req.Analyser, err = os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				u.Analyse = func(_ context.Context, req RekordboxAnalysisRequest) (RekordboxAnalysisResult, error) {
					f.check(t, 0, true)
					if req.backupTaken != filepath.Join(f.root, f.names[6]) {
						t.Fatalf("analysis did not reuse import backup: %q", req.backupTaken)
					}
					switch tc.name {
					case "analysis error":
						return RekordboxAnalysisResult{}, errors.New("analyser error")
					case "failed analysis track":
						return RekordboxAnalysisResult{Tracks: []AnalysisTrackResult{{Status: "failed"}}}, nil
					}
					return RekordboxAnalysisResult{Tracks: []AnalysisTrackResult{{Status: "analysed"}}}, nil
				}
			}
			plan, err := u.Plan(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			f.check(t, 0, false)
			if tc.name == "no changes" {
				plan.Rows = nil
			}
			_, err = u.Apply(ctx, req, plan)
			checkRetentionError(t, err, tc.wantErr)
			f.check(t, tc.removed, tc.newMade)
		})
	}
}

func TestStandaloneAnalysisBackupRetention(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	for _, tc := range []struct {
		name, wantErr string
		removed       int
		newMade       bool
	}{
		{"success", "", 2, true},
		{"pre-bridge analyser failure", "", 0, true},
		{"all analysers fail", "", 0, true},
		{"backup error", "backup failed", 0, false},
		{"write error", "write failed", 0, true},
		{"closed check after backup", "library open", 0, true},
		{"aborted", "restore the full library backup", 0, true},
		{"bridge row error", "", 0, true},
		{"unconfirmed row", "", 0, true},
		{"dry run", "", 0, false},
		{"no changes", "", 0, false},
		{"reused backup", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &analysisBridgeFake{
				inspect:  bridge.AnalysisInspectResponse{Contents: []bridge.AnalysisContent{{ID: "1", Path: "a.mp3"}, {ID: "2", Path: "b.mp3"}}},
				response: bridge.AnalysisApplyResponse{Rows: []bridge.AnalysisAppliedRow{{ID: "1"}, {ID: "2"}}},
			}
			u, req := analysisReq(t, b)
			req.BackupDir = t.TempDir()
			f := prepareRetention(t, req.DBDir, req.BackupDir)
			u.CreateBackup = nil
			u.Now = func() time.Time { return f.now }
			req.ContentIDs = []string{"1", "2"}
			req.DryRun = tc.name == "dry run"
			switch tc.name {
			case "backup error":
				u.CreateBackup = failTestBackup
			case "write error":
				b.applyErr = errors.New("write failed")
			case "closed check after backup":
				u.CheckClosed = func(context.Context, string) error {
					if _, err := os.Stat(filepath.Join(f.root, f.names[6])); err == nil {
						return errors.New("library open")
					}
					return nil
				}
			case "aborted":
				b.response.Aborted = "recovery failed"
			case "bridge row error":
				b.response.Rows[1].Error = "row write failed"
			case "unconfirmed row":
				b.response.Rows[1].ID = "unexpected"
			case "pre-bridge analyser failure", "all analysers fail":
				run := u.RunAnalyser
				u.RunAnalyser = func(ctx context.Context, bin, audio, mode, out, existing, notation string) (bridge.AnalysisResult, error) {
					if audio == "b.mp3" || tc.name == "all analysers fail" {
						return bridge.AnalysisResult{}, errors.New("decode failed")
					}
					return run(ctx, bin, audio, mode, out, existing, notation)
				}
				b.response.Rows = b.response.Rows[:1]
			case "no changes":
				b.inspect.Contents = nil
			case "reused backup":
				req.backupTaken = filepath.Join(f.root, f.names[5])
			}
			plan, err := u.Plan(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			f.check(t, 0, false)
			_, err = u.Apply(ctx, req, plan)
			checkRetentionError(t, err, tc.wantErr)
			f.check(t, tc.removed, tc.newMade)
		})
	}
}
