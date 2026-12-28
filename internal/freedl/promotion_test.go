package freedl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	plan := CapturePlan{PlaylistID: "playlist", Rows: []PlanRow{{RemoteID: "1", LocalPath: filepath.Join(job.LibraryDir, "track-1.mp3")}}}
	if err := WriteJSON(filepath.Join(job.LogDir, "run", "capture-plan.json"), plan); err != nil {
		b.Fatal(err)
	}
	writePromotionFile(b, filepath.Join(job.LogDir, "run", "capture.sync.scdl"), "soundcloud 1 master.wav\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := (Service{}).BuildPromotionPlan(context.Background(), config.Config{}, job, "run", TargetAuto)
		if err != nil || len(got.Rows) != 1 || !got.Rows[0].Selected {
			b.Fatalf("unexpected promotion: %+v, %v", got.Rows, err)
		}
	}
}
