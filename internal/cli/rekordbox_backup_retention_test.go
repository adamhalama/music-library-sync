package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	workflows "github.com/jaa/update-downloads/internal/app"
	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
)

func TestRekordboxBackupPruneOutput(t *testing.T) {
	const deletedPath = "/backups/rekordbox-dir-before-playlist-sync-20260101-120000"
	size := int64(1536)
	prune := &playlistsync.BackupPruneResult{
		Kept:       5,
		Deleted:    []playlistsync.DeletedBackup{{Path: deletedPath, BytesFreed: &size}},
		BytesFreed: &size,
		Warnings:   []string{"could not remove another backup"},
	}
	for _, tc := range []struct {
		name  string
		print func(*AppContext, *playlistsync.BackupPruneResult)
		keys  []string
	}{
		{"playlist", func(app *AppContext, prune *playlistsync.BackupPruneResult) {
			printPlaylistSyncApplyResult(app, playlistsync.Plan{}, bridge.ApplyResponse{}, "/backup", prune)
		}, []string{"applied", "backup_path", "result"}},
		{"folder", func(app *AppContext, prune *playlistsync.BackupPruneResult) {
			printPlaylistSyncApplyBatchResult(app, playlistsync.Plan{}, bridge.ApplyBatchResponse{}, "/backup", prune)
		}, []string{"applied", "backup_path", "result"}},
		{"source_import", func(app *AppContext, prune *playlistsync.BackupPruneResult) {
			printSourceImportResult(app, workflows.RekordboxSourceImportResult{Applied: true, BackupPath: "/backup", BackupPrune: prune})
		}, []string{"applied", "backup_path", "plan", "rows"}},
		{"analysis", func(app *AppContext, prune *playlistsync.BackupPruneResult) {
			printAnalysis(app, workflows.RekordboxAnalysisResult{BackupPath: "/backup", BackupPrune: prune})
		}, []string{"db_dir", "backup_path", "key_notation", "tracks"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			app := &AppContext{IO: IOStreams{Out: &out, ErrOut: &stderr}}
			tc.print(app, prune)
			if !strings.Contains(out.String(), "Removed old backup: "+deletedPath+" (1.5 KiB freed)") ||
				!strings.Contains(stderr.String(), "WARN: "+prune.Warnings[0]) {
				t.Fatalf("unexpected human output: %q, stderr: %q", &out, &stderr)
			}
			out.Reset()
			stderr.Reset()
			tc.print(app, &playlistsync.BackupPruneResult{Kept: 5})
			if !strings.Contains(out.String(), "Old backups: none to remove (5 kept)") || stderr.Len() != 0 {
				t.Fatalf("unexpected no-removals output: %q, stderr: %q", &out, &stderr)
			}

			app.Opts.JSON = true
			for _, value := range []*playlistsync.BackupPruneResult{prune, nil} {
				out.Reset()
				tc.print(app, value)
				var decoded map[string]json.RawMessage
				if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
					t.Fatal(err)
				}
				for _, key := range tc.keys {
					if _, ok := decoded[key]; !ok {
						t.Errorf("existing JSON field %q is missing", key)
					}
				}
				if raw, ok := decoded["backup_prune"]; ok != (value != nil) {
					t.Errorf("unexpected backup_prune field: %s", raw)
				} else if ok {
					var result playlistsync.BackupPruneResult
					if err := json.Unmarshal(raw, &result); err != nil {
						t.Fatal(err)
					}
					if result.BytesFreed == nil || *result.BytesFreed != size || len(result.Deleted) != 1 ||
						result.Deleted[0].Path != deletedPath || len(result.Warnings) != 1 {
						t.Fatalf("unexpected prune JSON: %s", raw)
					}
				}
			}
			if stderr.Len() != 0 {
				t.Fatalf("unexpected JSON stderr: %q", &stderr)
			}
		})
	}
}

func TestRekordboxBackupPruneTUISummary(t *testing.T) {
	prune := &playlistsync.BackupPruneResult{Warnings: []string{"cleanup warning"}}
	m := tuiRekordboxModel{}
	updated, _ := m.Update(tuiRekordboxApplyDoneMsg{
		Result: workflows.RekordboxPlaylistSyncApplyResult{BackupPath: "/backup", BackupPrune: prune},
	})
	lines := strings.Join(updated.doneLines(), "\n")
	for _, want := range []string{"Old backups: no folders removed", "WARN: cleanup warning"} {
		if !strings.Contains(lines, want) {
			t.Errorf("missing %q in %q", want, lines)
		}
	}
}
