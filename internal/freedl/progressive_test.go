package freedl

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/playlists"
)

func TestBuildCapturePlanProgressEmitsRowsBeforeDone(t *testing.T) {
	origStream := streamSoundCloudTracksFn
	origProbe := probeSoundCloudFreeDLFn
	origLocalProbe := probeLocalMediaFn
	t.Cleanup(func() {
		streamSoundCloudTracksFn = origStream
		probeSoundCloudFreeDLFn = origProbe
		probeLocalMediaFn = origLocalProbe
	})

	streamSoundCloudTracksFn = func(ctx context.Context, source config.Source, limit int, onTrack func(engine.SoundCloudRemoteTrack) error) ([]engine.SoundCloudRemoteTrack, error) {
		tracks := []engine.SoundCloudRemoteTrack{
			{ID: "111", Title: "First", URL: "https://soundcloud.com/u/first"},
			{ID: "222", Title: "Second", URL: "https://soundcloud.com/u/second"},
		}
		for _, track := range tracks {
			if err := onTrack(track); err != nil {
				return nil, err
			}
		}
		return tracks, nil
	}
	probeSoundCloudFreeDLFn = func(ctx context.Context, row engine.PlanRow) engine.SoundCloudFreeDLProbe {
		return engine.SoundCloudFreeDLProbe{
			Status:      engine.SoundCloudFreeDLAvailable,
			PurchaseURL: "https://hypeddit.com/u/" + row.RemoteID,
			Host:        "hypeddit.com",
		}
	}

	dir := t.TempDir()
	libraryDir := filepath.Join(dir, "library")
	if err := os.MkdirAll(libraryDir, 0o755); err != nil {
		t.Fatalf("mkdir library: %v", err)
	}
	localPath := filepath.Join(libraryDir, "First.m4a")
	if err := os.WriteFile(localPath, []byte("audio"), 0o644); err != nil {
		t.Fatalf("write local media: %v", err)
	}
	probeLocalMediaFn = func(_ context.Context, root string, candidate localMediaCandidate, _ time.Duration) (mediaFile, localMediaRecord) {
		record := localMediaRecord{
			Size:      candidate.Size,
			ModTimeNS: candidate.ModTimeNS,
			Title:     "First",
			Quality:   Quality{Codec: "aac", EffectiveBitrate: 192000},
		}
		return mediaFileFromRecord(root, candidate, record), record
	}
	main := config.DefaultConfig()
	main.Defaults.StateDir = filepath.Join(dir, "state")
	main.Defaults.ArchiveFile = "archive.txt"
	job := Job{
		ID:              "soundcloud-free-dl",
		Enabled:         true,
		SourceURL:       "https://soundcloud.com/u/likes",
		LibraryDir:      libraryDir,
		BufferDir:       filepath.Join(dir, "buffer"),
		BackupDir:       filepath.Join(dir, "backups"),
		LogDir:          filepath.Join(dir, "logs"),
		StateFile:       "soundcloud-free-dl.sync.scdl",
		PlanLimit:       2,
		DownloadOrder:   DefaultDownloadOrder,
		TargetFormat:    TargetAuto,
		MinMatchScore:   DefaultMinMatchScore,
		AmbiguityGap:    DefaultAmbiguityGap,
		ApplyPromotions: false,
	}

	events := Service{}.BuildCapturePlanProgress(context.Background(), main, job)
	rowBeforeDone := false
	localQualityBeforeDone := false
	var final CapturePlan
	for event := range events {
		switch event.Kind {
		case CapturePlanEventRow:
			if final.RunID == "" {
				rowBeforeDone = true
				if event.Row.RemoteID == "111" && event.Row.LocalQuality.Codec == "aac" {
					localQualityBeforeDone = true
				}
			}
		case CapturePlanEventDone:
			final = event.Plan
		case CapturePlanEventFailed:
			t.Fatalf("progressive plan failed: %v", event.Err)
		}
	}

	if !rowBeforeDone {
		t.Fatalf("expected at least one row event before final plan")
	}
	if !localQualityBeforeDone {
		t.Fatalf("expected local quality to populate before final plan")
	}
	if len(final.Rows) != 2 {
		t.Fatalf("expected 2 final rows, got %d", len(final.Rows))
	}
	for _, row := range final.Rows {
		if !row.Selectable || !row.Selected {
			t.Fatalf("expected row selectable and selected by default: %+v", row)
		}
	}
}

func TestCapturePlaylistMatchRejectsTrackOutsideSnapshot(t *testing.T) {
	snapshot := playlists.Snapshot{Tracks: []playlists.Track{{
		Artist: "Wanted Artist", Title: "Wanted Track", Path: "/Music/Wanted.m4a",
	}}}
	status, index, allowed := capturePlaylistMatch(playlists.NewMatchIndex(snapshot), "/Music/Other.m4a", "Other Artist - Other Track")
	if allowed || status != playlists.MatchNone || index != 0 {
		t.Fatalf("expected outside track to be rejected, got status=%s index=%d allowed=%t", status, index, allowed)
	}
}

func TestCapturePlaylistMatchAllowsExactPath(t *testing.T) {
	snapshot := playlists.Snapshot{Tracks: []playlists.Track{{
		Artist: "Wanted Artist", Title: "Wanted Track", Path: "/Music/Wanted.m4a",
	}}}
	status, index, allowed := capturePlaylistMatch(playlists.NewMatchIndex(snapshot), "/Music/Wanted.m4a", "renamed remote title")
	if !allowed || status != playlists.MatchPath || index != 1 {
		t.Fatalf("expected exact path match, got status=%s index=%d allowed=%t", status, index, allowed)
	}
}

func TestCapturePlanFileHidesPrivateLinksAndIsOwnerOnly(t *testing.T) {
	origStream, origProbe := streamSoundCloudTracksFn, probeSoundCloudFreeDLFn
	t.Cleanup(func() { streamSoundCloudTracksFn, probeSoundCloudFreeDLFn = origStream, origProbe })
	const sourceURL = "https://fixture-user:fixture-pass@soundcloud.com/u/sets/name/s-SECRET?key=fixture-query#fixture-fragment"
	const trackURL = "https://soundcloud.com/u/first/s-SECRET2"
	streamSoundCloudTracksFn = func(_ context.Context, source config.Source, _ int, onTrack func(engine.SoundCloudRemoteTrack) error) ([]engine.SoundCloudRemoteTrack, error) {
		if source.URL != sourceURL {
			t.Errorf("enumeration URL changed: %q", source.URL)
		}
		track := engine.SoundCloudRemoteTrack{ID: "111", Title: "First", URL: trackURL}
		return []engine.SoundCloudRemoteTrack{track}, onTrack(track)
	}
	probeSoundCloudFreeDLFn = func(_ context.Context, row engine.PlanRow) engine.SoundCloudFreeDLProbe {
		if row.RemoteURL != trackURL {
			t.Errorf("probe URL changed: %q", row.RemoteURL)
		}
		return engine.SoundCloudFreeDLProbe{
			Status: engine.SoundCloudFreeDLLookupFailed, Err: "Get " + trackURL + ": token s-SECRET2",
			PurchaseURL: "https://fixture-user:fixture-pass@hypeddit.com/a?fixture-query",
		}
	}
	dir := t.TempDir()
	main := config.DefaultConfig()
	main.Defaults.StateDir = filepath.Join(dir, "state")
	job := Job{
		ID: "free", SourceURL: sourceURL, LibraryDir: filepath.Join(dir, "library"), BufferDir: filepath.Join(dir, "buffer"),
		BackupDir: filepath.Join(dir, "backups"), LogDir: filepath.Join(dir, "logs"), StateFile: "free.sync.scdl", PlanLimit: 1,
	}
	if err := os.MkdirAll(job.LibraryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	logDir := filepath.Join(job.LogDir, now.Format("20060102-150405"))
	path := filepath.Join(logDir, "capture-plan.json")
	// An older build left a readable plan. Replacement must not keep its mode
	// or write through its inode, which another name still refers to.
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldLink := filepath.Join(dir, "old-plan")
	if err := os.Link(path, oldLink); err != nil {
		t.Fatal(err)
	}

	plan, err := Service{Now: func() time.Time { return now }}.BuildCapturePlan(context.Background(), main, job)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Job.SourceURL != sourceURL || len(plan.Rows) != 1 || plan.Rows[0].RemoteURL != trackURL {
		t.Fatalf("the in-memory plan lost its execution URLs: %+v", plan)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(payload); strings.Contains(text, "SECRET") || strings.Contains(text, "fixture-") {
		t.Fatalf("capture plan exposes a private URL: %s", text)
	}
	saved, err := readCapturePlan(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Job.SourceURL != "https://soundcloud.com/u/sets/name/s-REDACTED" || saved.Rows[0].RemoteID != "111" ||
		saved.Rows[0].RemoteURL != "https://soundcloud.com/u/first/s-REDACTED" || saved.Rows[0].FreeDLProbe.PurchaseURL != "https://hypeddit.com/a" {
		t.Fatalf("unexpected saved plan: %+v", saved)
	}
	assertOwnerOnly(t, path)
	if old, err := os.ReadFile(oldLink); err != nil || string(old) != "old" {
		t.Fatalf("the old plan was modified in place: %q, %v", old, err)
	}
	entries, err := os.ReadDir(logDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary plan files left behind: %v, %v", entries, err)
	}
}

func TestPromotionPlanFileHidesPrivateLink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "promotion-plan.json")
	plan := PromotionPlan{Job: Job{SourceURL: "https://soundcloud.com/u/sets/name/s-SECRET"}}
	if err := WriteJSON(path, plan.forDisk()); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(payload), "SECRET") || !strings.Contains(string(payload), "s-REDACTED") {
		t.Fatalf("unexpected promotion plan: %s, %v", payload, err)
	}
	assertOwnerOnly(t, path)
}

func assertOwnerOnly(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); runtime.GOOS != "windows" && got != 0o600 {
		t.Fatalf("%s mode = %o, want 600", filepath.Base(path), got)
	}
}
