package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
)

func TestParseSoundCloudHydratedSound(t *testing.T) {
	document := `<html><head></head><body><script>window.__sc_hydration = [{"hydratable":"sound","data":{"id":2210531636,"title":"PICHI - BO FUNK [FREE DL]","genre":"Trance","artwork_url":"https://i1.sndcdn.com/artworks-abc-large.jpg","purchase_url":"https://hypeddit.com/pichi/pichibofunk","permalink_url":"https://soundcloud.com/pichipichipichipichipichi/bofunkpicho","user":{"username":"PICHI","avatar_url":"https://i1.sndcdn.com/avatars-def-large.jpg"}}}];</script></body></html>`

	sound, err := parseSoundCloudHydratedSound(document)
	if err != nil {
		t.Fatalf("parse soundcloud hydration: %v", err)
	}
	if sound.ID != 2210531636 {
		t.Fatalf("expected sound id 2210531636, got %d", sound.ID)
	}
	if sound.PurchaseURL != "https://hypeddit.com/pichi/pichibofunk" {
		t.Fatalf("unexpected purchase_url: %q", sound.PurchaseURL)
	}
	if sound.ArtworkURL != "https://i1.sndcdn.com/artworks-abc-large.jpg" {
		t.Fatalf("unexpected artwork_url: %q", sound.ArtworkURL)
	}
	if sound.User.Username != "PICHI" {
		t.Fatalf("unexpected username: %q", sound.User.Username)
	}
}

func TestExtractSoundCloudBuyURLFallback(t *testing.T) {
	document := `<a href="https://hypeddit.com/pichi/pichibofunk">Buy PICHI - BO FUNK [FREE DL]</a>`
	got := extractSoundCloudBuyURLFallback(document)
	if got != "https://hypeddit.com/pichi/pichibofunk" {
		t.Fatalf("unexpected fallback url: %q", got)
	}
}

func TestIsHypedditPurchaseURL(t *testing.T) {
	if !isHypedditPurchaseURL("https://hypeddit.com/pichi/pichibofunk") {
		t.Fatalf("expected hypeddit host to be detected")
	}
	if !isHypedditPurchaseURL("https://www.hypeddit.com/track/abc") {
		t.Fatalf("expected hypeddit subdomain to be detected")
	}
	if isHypedditPurchaseURL("https://example.com/track/abc") {
		t.Fatalf("did not expect non-hypeddit host to be detected")
	}
	// The URL is handed to the OS URL handler, so the host allowlist is not
	// enough on its own: only plain web schemes may pass.
	for _, raw := range []string{
		"ftp://hypeddit.com/track/abc",
		"file://hypeddit.com/track/abc",
		"javascript:alert(1)",
	} {
		if isHypedditPurchaseURL(raw) {
			t.Fatalf("did not expect %q to be treated as a purchase URL", raw)
		}
	}
	if !isHypedditPurchaseURL("HTTP://hypeddit.com/track/abc") {
		t.Fatalf("expected scheme comparison to be case-insensitive")
	}
}

func TestSelectBrowserDownloadCandidatePrefersMetadataMatch(t *testing.T) {
	now := time.Now()
	before := map[string]mediaFileSnapshot{}
	after := map[string]mediaFileSnapshot{
		"Stara - Uh Oh.m4a": {
			Size:    10,
			ModTime: now.Add(-1 * time.Second),
		},
		"MASTER BOFUNK.wav": {
			Size:    20,
			ModTime: now,
		},
	}
	metadata := soundCloudFreeDownloadMetadata{
		Title:  "BO FUNK",
		Artist: "PICHI",
	}
	got := selectBrowserDownloadCandidate(before, after, metadata)
	if got != "MASTER BOFUNK.wav" {
		t.Fatalf("expected metadata-matching candidate, got %q", got)
	}
}

func TestBrowserOpenCommandDarwinDefault(t *testing.T) {
	origGOOS := runtimeGOOS
	runtimeGOOS = "darwin"
	t.Cleanup(func() {
		runtimeGOOS = origGOOS
	})

	origApp := os.Getenv("UDL_FREEDL_BROWSER_APP")
	if err := os.Setenv("UDL_FREEDL_BROWSER_APP", ""); err != nil {
		t.Fatalf("unset browser app env: %v", err)
	}
	t.Cleanup(func() {
		if setErr := os.Setenv("UDL_FREEDL_BROWSER_APP", origApp); setErr != nil {
			t.Fatalf("restore browser app env: %v", setErr)
		}
	})

	bin, args, err := browserOpenCommand("https://hypeddit.com/pichi/pichibofunk")
	if err != nil {
		t.Fatalf("browserOpenCommand: %v", err)
	}
	if bin != "open" {
		t.Fatalf("expected open binary, got %q", bin)
	}
	wantArgs := []string{"-a", "Helium", "https://hypeddit.com/pichi/pichibofunk"}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("expected args %v, got %v", wantArgs, args)
	}
}

func TestBrowserOpenCommandDarwinWithAppOverride(t *testing.T) {
	origGOOS := runtimeGOOS
	runtimeGOOS = "darwin"
	t.Cleanup(func() {
		runtimeGOOS = origGOOS
	})

	origApp := os.Getenv("UDL_FREEDL_BROWSER_APP")
	if err := os.Setenv("UDL_FREEDL_BROWSER_APP", "Helium"); err != nil {
		t.Fatalf("set browser app env: %v", err)
	}
	t.Cleanup(func() {
		if setErr := os.Setenv("UDL_FREEDL_BROWSER_APP", origApp); setErr != nil {
			t.Fatalf("restore browser app env: %v", setErr)
		}
	})

	bin, args, err := browserOpenCommand("https://hypeddit.com/pichi/pichibofunk")
	if err != nil {
		t.Fatalf("browserOpenCommand: %v", err)
	}
	if bin != "open" {
		t.Fatalf("expected open binary, got %q", bin)
	}
	wantArgs := []string{"-a", "Helium", "https://hypeddit.com/pichi/pichibofunk"}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("expected args %v, got %v", wantArgs, args)
	}
}

func TestOpenURLInBrowserPropagatesLaunchFailure(t *testing.T) {
	origRunBrowserCommand := runBrowserCommandFn
	runBrowserCommandFn = func(ctx context.Context, bin string, args ...string) error {
		return fmt.Errorf("open failed")
	}
	t.Cleanup(func() {
		runBrowserCommandFn = origRunBrowserCommand
	})

	err := openURLInBrowser(context.Background(), "https://hypeddit.com/pichi/pichibofunk")
	if err == nil {
		t.Fatalf("expected launch failure")
	}
	if !strings.Contains(err.Error(), "browser launch command failed") {
		t.Fatalf("expected wrapped launch error, got %v", err)
	}
}

func TestSnapshotMediaFilesIncludesAIF(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "Rare Mamba - 150cc [RV014].aif")
	if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
		t.Fatalf("write media: %v", err)
	}

	snapshot, err := snapshotMediaFiles(tmp)
	if err != nil {
		t.Fatalf("snapshot media files: %v", err)
	}
	if _, ok := snapshot[filepath.Base(path)]; !ok {
		t.Fatalf("expected .aif file to be detected in media snapshot, got %+v", snapshot)
	}
}

func TestHasBrowserInProgressActivity(t *testing.T) {
	now := time.Now()
	before := map[string]mediaFileSnapshot{
		"track.crdownload": {
			Size:    10,
			ModTime: now,
		},
	}
	after := map[string]mediaFileSnapshot{
		"track.crdownload": {
			Size:    20,
			ModTime: now.Add(1 * time.Second),
		},
	}
	if !hasBrowserInProgressActivity(before, after) {
		t.Fatalf("expected in-progress activity when size/modtime changes")
	}
}

func TestResolveBrowserDownloadIdleTimeoutOverride(t *testing.T) {
	orig := os.Getenv("UDL_FREEDL_BROWSER_IDLE_TIMEOUT")
	if err := os.Setenv("UDL_FREEDL_BROWSER_IDLE_TIMEOUT", "30s"); err != nil {
		t.Fatalf("set idle timeout override: %v", err)
	}
	t.Cleanup(func() {
		if setErr := os.Setenv("UDL_FREEDL_BROWSER_IDLE_TIMEOUT", orig); setErr != nil {
			t.Fatalf("restore idle timeout override: %v", setErr)
		}
	})

	got := resolveBrowserDownloadIdleTimeout(5 * time.Minute)
	if got != 30*time.Second {
		t.Fatalf("expected 30s idle timeout override, got %s", got)
	}
}

func TestResolveSoundCloudArtworkURLUpgradesLargeVariant(t *testing.T) {
	got := resolveSoundCloudArtworkURL("https://i1.sndcdn.com/artworks-abc-large.jpg")
	want := "https://i1.sndcdn.com/artworks-abc-t500x500.jpg"
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

func TestInferArtworkFileExtensionFromContentType(t *testing.T) {
	got := inferArtworkFileExtension("image/png", "")
	if got != ".png" {
		t.Fatalf("expected .png, got %q", got)
	}
}

func TestResolveSoundCloudFreeDLStuckLogPath(t *testing.T) {
	got, err := resolveSoundCloudFreeDLStuckLogPath("/tmp/udl-state", "sc-free")
	if err != nil {
		t.Fatalf("resolve stuck log path: %v", err)
	}
	want := filepath.Clean("/tmp/udl-state/sc-free.freedl-stuck.jsonl")
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

func TestAppendSoundCloudFreeDLStuckRecordWritesJSONL(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "state", "sc-free.freedl-stuck.jsonl")
	record := soundCloudFreeDLStuckRecord{
		Timestamp:   "2026-02-27T00:00:00Z",
		SourceID:    "sc-free",
		TrackID:     "111",
		Title:       "Launch Fail",
		PurchaseURL: "https://hypeddit.com/pichi/111",
		Stage:       "browser-launch",
		Error:       "launch failed",
		Strategy:    "browser-handoff",
	}

	if err := appendSoundCloudFreeDLStuckRecord(path, record); err != nil {
		t.Fatalf("append stuck record: %v", err)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read stuck log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(payload)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected one stuck record line, got %d", len(lines))
	}
	decoded := soundCloudFreeDLStuckRecord{}
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil {
		t.Fatalf("decode stuck record: %v", err)
	}
	if decoded.TrackID != "111" || decoded.Stage != "browser-launch" {
		t.Fatalf("unexpected decoded record: %+v", decoded)
	}
}

func TestBrowserDownloadCopyRefusesExistingDestination(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "download.mp3")
	destination := filepath.Join(dir, "existing.mp3")
	for path, content := range map[string]string{source: "download", destination: "original"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := copyBrowserDownload(source, destination); !errors.Is(err, os.ErrExist) {
		t.Fatalf("copy over original returned %v", err)
	}
	content, err := os.ReadFile(destination)
	if err != nil || string(content) != "original" {
		t.Fatalf("original destination = %q, %v", content, err)
	}
}

func TestFreeDLProbeErrorRedactsPrivateTrackSecret(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // No request leaves the process.
	_, err := fetchSoundCloudFreeDownloadMetadata(ctx, soundCloudRemoteTrack{ID: "1", URL: "https://soundcloud.com/user/track/s-SECRET"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lost the request failure cause: %v", err)
	}
	for _, raw := range []string{"https://soundcloud.com/user/track/s-SECRET", "https://soundcloud.com/user/track/s-SECRET%zz"} {
		probe := ProbeSoundCloudFreeDL(ctx, PlanRow{RemoteID: "1", RemoteURL: raw})
		if probe.Status != SoundCloudFreeDLLookupFailed || probe.Err == "" || strings.Contains(probe.Err, "SECRET") {
			t.Fatalf("unexpected probe: %+v", probe)
		}
	}
}

func TestSoundCloudFreeDLFailureRecordsRedactPrivateTrackSecret(t *testing.T) {
	originalEnumerate, originalFetch := enumerateSoundCloudTracksFn, fetchSoundCloudFreeDownloadMetadataFn
	originalOpen, originalDetect, originalDir := openURLInBrowserFn, detectBrowserDownloadedFileFn, browserDownloadsDirFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn, fetchSoundCloudFreeDownloadMetadataFn = originalEnumerate, originalFetch
		openURLInBrowserFn, detectBrowserDownloadedFileFn, browserDownloadsDirFn = originalOpen, originalDetect, originalDir
	})
	const trackURL = "https://soundcloud.com/user/track/s-SECRET"
	enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{{ID: "111", Title: "Track", URL: trackURL}}, nil
	}
	fetched := ""
	fetchSoundCloudFreeDownloadMetadataFn = func(_ context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		fetched = track.URL
		return soundCloudFreeDownloadMetadata{ID: track.ID, Title: track.Title, SoundCloudURL: track.URL, PurchaseURL: "https://hypeddit.com/a/b"}, nil
	}
	downloads := t.TempDir()
	browserDownloadsDirFn = func() (string, error) { return downloads, nil }
	openURLInBrowserFn = func(context.Context, string) error { return nil }
	for _, failure := range []error{errBrowserDownloadIdleTimeout, errors.New("detect failed")} {
		detectBrowserDownloadedFileFn = func(context.Context, string, map[string]mediaFileSnapshot, time.Duration, soundCloudFreeDownloadMetadata) (string, error) {
			return "", failure
		}
		cfg := config.Config{
			Defaults: config.Defaults{StateDir: t.TempDir(), ArchiveFile: "archive.txt", Threads: 1},
			Sources: []config.Source{{
				ID: "free", Enabled: true, Type: config.SourceTypeSoundCloud, TargetDir: t.TempDir(), URL: "https://soundcloud.com/user",
				StateFile: "free.sync.scdl", Adapter: config.AdapterSpec{Kind: "scdl-freedl"},
			}},
		}
		var events bytes.Buffer
		syncer := NewSyncer(map[string]Adapter{"scdl-freedl": fakeAdapter{}}, &freeDownloadRunner{}, output.NewJSONEmitter(&events))
		if _, err := syncer.Sync(context.Background(), cfg, SyncOptions{}); err != nil {
			t.Fatal(err)
		}
		if fetched != trackURL {
			t.Fatalf("lookup URL changed: %q", fetched)
		}
		stuckPath, err := resolveSoundCloudFreeDLStuckLogPath(cfg.Defaults.StateDir, "free")
		if err != nil {
			t.Fatal(err)
		}
		stuck, err := os.ReadFile(stuckPath)
		if err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{"events": events.String(), "stuck log": string(stuck)} {
			if strings.Contains(data, "SECRET") || !strings.Contains(data, "https://soundcloud.com/user/track/s-REDACTED") {
				t.Errorf("unexpected %s after %v: %s", name, failure, data)
			}
		}
	}
}

func TestBrowserLaunchFailureRedactsPrivateURLs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	originalEnumerate, originalFetch := enumerateSoundCloudTracksFn, fetchSoundCloudFreeDownloadMetadataFn
	originalDir, originalGOOS := browserDownloadsDirFn, runtimeGOOS
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn, fetchSoundCloudFreeDownloadMetadataFn = originalEnumerate, originalFetch
		browserDownloadsDirFn, runtimeGOOS = originalDir, originalGOOS
	})
	const trackURL = "https://soundcloud.com/user/track/s-SECRET"
	const purchaseURL = "https://fixture-user:fixture-pass@hypeddit.com/a/b?token=fixture-query#fixture-fragment"
	enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{{ID: "111", Title: "Track", URL: trackURL}}, nil
	}
	fetchSoundCloudFreeDownloadMetadataFn = func(_ context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		return soundCloudFreeDownloadMetadata{ID: track.ID, Title: track.Title, SoundCloudURL: track.URL, PurchaseURL: purchaseURL}, nil
	}
	downloads := t.TempDir()
	browserDownloadsDirFn = func() (string, error) { return downloads, nil }

	// The launcher echoes its argument, a normalized copy and the track link.
	bin := t.TempDir()
	opened := filepath.Join(bin, "opened")
	script := "#!/bin/sh\nprintf %s \"$1\" > '" + opened + "'\necho \"cannot open $1\"\n" +
		"echo 'tried https://fixture-user@hypeddit.com:443/a/b/?token=fixture-query, referrer " + trackURL + "' >&2\nexit 4\n"
	if err := os.WriteFile(filepath.Join(bin, "xdg-open"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	runtimeGOOS = "linux"

	cfg := config.Config{
		Defaults: config.Defaults{StateDir: t.TempDir(), ArchiveFile: "archive.txt", Threads: 1},
		Sources: []config.Source{{
			ID: "free", Enabled: true, Type: config.SourceTypeSoundCloud, TargetDir: t.TempDir(), URL: "https://soundcloud.com/user",
			StateFile: "free.sync.scdl", Adapter: config.AdapterSpec{Kind: "scdl-freedl"},
		}},
	}
	var events bytes.Buffer
	syncer := NewSyncer(map[string]Adapter{"scdl-freedl": fakeAdapter{}}, &freeDownloadRunner{}, output.NewJSONEmitter(&events))
	if result, err := syncer.Sync(context.Background(), cfg, SyncOptions{}); err != nil || result.Failed != 1 {
		t.Fatalf("expected one browser failure, got %+v, %v", result, err)
	}
	if got, err := os.ReadFile(opened); err != nil || string(got) != purchaseURL {
		t.Fatalf("browser URL changed: %q, %v", got, err)
	}
	stuckPath, err := resolveSoundCloudFreeDLStuckLogPath(cfg.Defaults.StateDir, "free")
	if err != nil {
		t.Fatal(err)
	}
	stuck, err := os.ReadFile(stuckPath)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"events": events.String(), "stuck log": string(stuck)} {
		if strings.Contains(data, "fixture-") || strings.Contains(data, "SECRET") || !strings.Contains(data, "cannot open https://hypeddit.com/a/b") || !strings.Contains(data, "exit status 4") {
			t.Errorf("unexpected %s: %s", name, data)
		}
	}
}

func TestMetadataWarningRedactsPrivateTrackSecret(t *testing.T) {
	original := applySoundCloudTrackMetadataFn
	t.Cleanup(func() { applySoundCloudTrackMetadataFn = original })
	metadata := soundCloudFreeDownloadMetadata{ID: "111", Title: "Track", SoundCloudURL: "https://soundcloud.com/user/track/s-SECRET"}
	applySoundCloudTrackMetadataFn = func(_ context.Context, _ string, metadata soundCloudFreeDownloadMetadata) error {
		return errors.New("ffmpeg: comment=" + metadata.SoundCloudURL)
	}
	downloaded := filepath.Join(t.TempDir(), "track.mp3")
	if err := os.WriteFile(downloaded, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	syncer := NewSyncer(nil, nil, output.NewJSONEmitter(&events))
	if _, err := syncer.stageBrowserDownload(context.Background(), "free", downloaded, t.TempDir(), metadata); err != nil {
		t.Fatal(err)
	}
	if text := events.String(); strings.Contains(text, "SECRET") || !strings.Contains(text, "comment=https://soundcloud.com/user/track/s-REDACTED") {
		t.Fatalf("unexpected warning: %s", text)
	}
}
