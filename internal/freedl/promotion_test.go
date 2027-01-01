package freedl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
)

func writePromotionFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func promotionFixture(t testing.TB) Job {
	t.Helper()
	root := t.TempDir()
	// Keep the cost of spawning both probes without requiring a media installation.
	probe := filepath.Join(root, "ffprobe")
	writePromotionFile(t, probe, `#!/bin/sh
for path do :; done
if [ -n "$PROBE_LOG" ]; then printf '%s\n' "$path" >> "$PROBE_LOG"; fi
echo '{"streams":[{"codec_name":"flac","bit_rate":"800000"}]}'
`)
	if err := os.Chmod(probe, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	t.Setenv("PROBE_LOG", "")
	return Job{
		LibraryDir:    filepath.Join(root, "library"),
		BufferDir:     filepath.Join(root, "buffer"),
		BackupDir:     filepath.Join(root, "backup"),
		LogDir:        filepath.Join(root, "log"),
		MinMatchScore: DefaultMinMatchScore,
		AmbiguityGap:  DefaultAmbiguityGap,
	}
}

func BenchmarkPlaylistPromotion(b *testing.B) {
	job := promotionFixture(b)
	for i := 0; i < 64; i++ {
		writePromotionFile(b, filepath.Join(job.LibraryDir, fmt.Sprintf("track-%d.mp3", i)), "audio")
	}
	writePromotionFile(b, filepath.Join(job.BufferDir, "run", "downloads", "master.wav"), "audio")
	plan := CapturePlan{RunID: "run", PlaylistID: "favorites", Rows: []PlanRow{{RemoteID: "1", LocalPath: filepath.Join(job.LibraryDir, "track-1.mp3")}}}
	if err := WriteJSON(filepath.Join(job.LogDir, "run", "capture-plan.json"), plan); err != nil {
		b.Fatal(err)
	}
	writePromotionFile(b, filepath.Join(job.LogDir, "run", "capture.sync.scdl"), "soundcloud 1 master.wav\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := (Service{}).BuildPromotionPlan(context.Background(), config.Config{}, job, "run", "favorites", TargetAuto)
		if err != nil || len(got.Rows) != 1 || !got.Rows[0].Selected {
			b.Fatalf("unexpected promotion: %+v, %v", got.Rows, err)
		}
	}
}

func TestPlaylistPromotionProbesOnlyMatchedFiles(t *testing.T) {
	job := promotionFixture(t)
	log := filepath.Join(job.LogDir, "run")
	probeLog := filepath.Join(log, "probes")
	t.Setenv("PROBE_LOG", probeLog)
	downloads := filepath.Join(job.BufferDir, "run", "downloads")
	local := filepath.Join(job.LibraryDir, "nested", "original.mp3")
	download := filepath.Join(downloads, "renamed master.wav")
	decoy := filepath.Join(job.LibraryDir, "renamed master.mp3")
	staged := filepath.Join(job.LibraryDir, ".udl-stage", "hidden.mp3")
	outside := filepath.Join(job.LibraryDir, "..", "outside.mp3")
	for _, path := range []string{local, download, decoy, staged, outside,
		filepath.Join(downloads, "unused.wav"), filepath.Join(downloads, ".udl-stage", "hidden.wav")} {
		writePromotionFile(t, path, "audio")
	}
	capture := CapturePlan{RunID: "run", PlaylistID: "favorites", Rows: []PlanRow{
		{RemoteID: "1", LocalPath: decoy},
		{RemoteID: "1", LocalPath: local}, // Last nonempty path for an ID wins.
		{RemoteID: "2", LocalPath: decoy},
		{RemoteID: "3", LocalPath: staged},
		{RemoteID: "4", LocalPath: outside},
		{RemoteID: "5", LocalPath: decoy},
		{RemoteID: "6", LocalPath: decoy},
		{RemoteID: "7", LocalPath: "bad\x00path.mp3"},
	}}
	if err := WriteJSON(filepath.Join(log, "capture-plan.json"), capture); err != nil {
		t.Fatal(err)
	}
	writePromotionFile(t, filepath.Join(log, "capture.sync.scdl"), `soundcloud 1 missing.wav
soundcloud 1 renamed master.wav
soundcloud 1 unused.wav
soundcloud 2 renamed master.wav
soundcloud 3 unused.wav
soundcloud 4 unused.wav
soundcloud 5 .udl-stage/hidden.wav
soundcloud 6 ../outside.wav
soundcloud 7 unused.wav
soundcloud 8 unused.wav
soundcloud 9
`)
	service := Service{}
	plan, err := service.BuildPromotionPlan(context.Background(), config.Config{}, job, "run", "favorites", TargetAuto)
	if err != nil || len(plan.Rows) != 1 {
		t.Fatalf("unexpected promotion: %+v, %v", plan.Rows, err)
	}
	row := plan.Rows[0]
	if row.LibraryPath != local || row.FreeDLPath != download || row.Score != 100 || !row.Selected || row.OriginalQuality.Codec != "flac" {
		t.Fatalf("unexpected identity assignment: %+v", row)
	}
	probes, err := os.ReadFile(probeLog)
	if err != nil || string(probes) != download+"\n"+download+"\n"+local+"\n"+local+"\n" {
		t.Fatalf("unexpected probe calls: %q, %v", probes, err)
	}
	asked := false
	result := service.ApplyPromotionPlan(context.Background(), plan, func(prompt string, defaultYes bool) (bool, error) {
		asked = true
		if defaultYes || !strings.Contains(prompt, local) {
			t.Fatalf("unexpected replacement confirmation: %q, default yes=%t", prompt, defaultYes)
		}
		return false, nil
	})
	if !asked || result.Replaced != 0 || len(result.Kept) != 1 {
		t.Fatalf("declined replacement: %+v", result)
	}

	cfg := config.Config{Sources: []config.Source{{TargetDir: job.LibraryDir, Sync: config.SyncPolicy{AppendOnly: true}}}}
	protected, err := service.BuildPromotionPlan(context.Background(), cfg, job, "run", "favorites", TargetAuto)
	if err != nil || len(protected.Rows) != 1 || protected.Rows[0].Reason != AppendOnlyPromotionReason ||
		protected.Rows[0].Selected || len(protected.SongChanges()) != 0 {
		t.Fatalf("unexpected protected plan: %+v, %v", protected.Rows, err)
	}
}

func TestPromotionWithoutCaptureState(t *testing.T) {
	job := promotionFixture(t)
	log := filepath.Join(job.LogDir, "run")
	probeLog := filepath.Join(log, "probes")
	t.Setenv("PROBE_LOG", probeLog)
	local := filepath.Join(job.LibraryDir, "track.mp3")
	writePromotionFile(t, local, "audio")
	writePromotionFile(t, filepath.Join(job.BufferDir, "run", "downloads", "track.wav"), "audio")
	capture := CapturePlan{RunID: "run", PlaylistID: "favorites", Rows: []PlanRow{{RemoteID: "1", LocalPath: local}}}
	if err := WriteJSON(filepath.Join(log, "capture-plan.json"), capture); err != nil {
		t.Fatal(err)
	}
	service := Service{}
	plan, err := service.BuildPromotionPlan(context.Background(), config.Config{}, job, "run", "favorites", TargetAuto)
	if err != nil || len(plan.Rows) != 0 {
		t.Fatalf("expected no playlist matches: %+v, %v", plan.Rows, err)
	}
	if _, err := os.Stat(probeLog); !os.IsNotExist(err) {
		t.Fatalf("unexpected probes with no capture state: %v", err)
	}

	capture.PlaylistID = ""
	if err := WriteJSON(filepath.Join(log, "capture-plan.json"), capture); err != nil {
		t.Fatal(err)
	}
	plan, err = service.BuildPromotionPlan(context.Background(), config.Config{}, job, "run", "", TargetAuto)
	if err != nil || len(plan.Rows) != 1 || !plan.Rows[0].Selected || plan.Rows[0].Score != 90 {
		t.Fatalf("expected semantic match: %+v, %v", plan.Rows, err)
	}
}

// The fixture's download matches a library file by title, so any fallback to
// semantic matching would select it.
func TestPromotionCapturePlanScope(t *testing.T) {
	write := func(content string) func(*testing.T, string) {
		return func(t *testing.T, path string) { writePromotionFile(t, path, content) }
	}
	missing := func(*testing.T, string) {}
	for _, tc := range []struct {
		name       string
		playlistID string
		setup      func(*testing.T, string)
		wantErr    string // Empty means the semantic match is expected.
	}{
		{"playlist missing", "favorites", missing, "no such file"},
		{"playlist not a file", "favorites", func(t *testing.T, path string) {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
		}, "read capture plan"},
		{"playlist permission denied", "favorites", func(t *testing.T, path string) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores file modes")
			}
			writePromotionFile(t, path, `{"playlist_id":"favorites"}`)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		}, "permission denied"},
		{"playlist empty file", "favorites", write(""), "unexpected end of JSON"},
		{"playlist truncated", "favorites", write(`{"playlist_id":"favorites","rows":[`), "unexpected end of JSON"},
		{"playlist invalid JSON", "favorites", write("not json"), "invalid character"},
		{"playlist wrong type", "favorites", write(`{"playlist_id":"favorites","rows":"x"}`), "cannot unmarshal"},
		{"playlist empty object", "favorites", write(`{}`), `run ID "", expected "run"`},
		{"playlist null", "favorites", write(`null`), `run ID "", expected "run"`},
		{"playlist other run", "favorites", write(`{"run_id":"old","playlist_id":"favorites"}`), `run ID "old"`},
		{"playlist scope lost", "favorites", write(`{"run_id":"run"}`), `playlist scope "", expected "favorites"`},
		{"playlist scope changed", "favorites", write(`{"run_id":"run","playlist_id":"other"}`), `playlist scope "other"`},
		{"ordinary without plan", "", missing, ""},
		{"ordinary with plan", "", write(`{"run_id":"run","rows":[]}`), ""},
		{"ordinary corrupt", "", write("not json"), "invalid character"},
		{"ordinary empty object", "", write(`{}`), `run ID "", expected "run"`},
		{"ordinary null", "", write(`null`), `run ID "", expected "run"`},
		{"ordinary with playlist plan", "", write(`{"run_id":"run","playlist_id":"favorites"}`), `playlist scope "favorites"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := promotionFixture(t)
			log := filepath.Join(job.LogDir, "run")
			probeLog := filepath.Join(job.LogDir, "probes")
			writePromotionFile(t, probeLog, "")
			t.Setenv("PROBE_LOG", probeLog)
			writePromotionFile(t, filepath.Join(job.LibraryDir, "track.mp3"), "audio")
			writePromotionFile(t, filepath.Join(job.BufferDir, "run", "downloads", "track.wav"), "audio")
			tc.setup(t, filepath.Join(log, "capture-plan.json"))

			plan, err := (Service{}).BuildPromotionPlan(context.Background(), config.Config{}, job, "run", tc.playlistID, TargetAuto)
			if tc.wantErr == "" {
				if err != nil || len(plan.Rows) != 1 || !plan.Rows[0].Selected || plan.Rows[0].Score != 90 {
					t.Fatalf("expected a semantic match: %+v, %v", plan.Rows, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "capture-plan.json") {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if len(plan.Rows) != 0 {
				t.Fatalf("a rejected plan has rows: %+v", plan.Rows)
			}
			if probes, err := os.ReadFile(probeLog); err != nil || len(probes) != 0 {
				t.Fatalf("probed files before rejecting the plan: %q, %v", probes, err)
			}
			if _, err := os.Stat(filepath.Join(log, "promotion-plan.json")); !os.IsNotExist(err) {
				t.Fatalf("saved a rejected promotion plan: %v", err)
			}
		})
	}
}
