package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
)

func TestSoundCloudLongTrackSkipRepeatsWithoutWrites(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       string
		appendOnly bool
		plan       bool
	}{
		{name: "standard", kind: "scdl"},
		{name: "interactive", kind: "scdl", plan: true},
		{name: "append only", kind: "scdl", appendOnly: true},
		{name: "free download", kind: "scdl-freedl"},
		{name: "selected free download", kind: "scdl-freedl", plan: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := longTrackTestConfig(t, tc.kind)
			source := &cfg.Sources[0]
			source.Sync.AppendOnly = tc.appendOnly
			tracks := []soundCloudRemoteTrack{
				{ID: "123", Title: "NA", URL: "https://soundcloud.com/artist/extended-mix"},
				{ID: "456", Title: "Existing", URL: "https://soundcloud.com/artist/existing"},
			}
			stubLongTrackListing(t, tracks)
			lookupCalls := make(chan string, 8)
			stubTrackDuration(t, func(_ context.Context, track soundCloudRemoteTrack) (float64, string) {
				lookupCalls <- track.ID
				return 3529.046, "Extended Mix"
			})
			statePath, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
			if err != nil {
				t.Fatal(err)
			}
			archivePath, err := resolveSoundCloudArchivePath(*source, cfg.Defaults)
			if err != nil {
				t.Fatal(err)
			}
			existingPath := filepath.Join(source.TargetDir, "Existing.m4a")
			originals := map[string]string{
				statePath:    "soundcloud 456 Existing.m4a\r\n\n",
				archivePath:  "soundcloud 456\r\n\n",
				existingPath: "existing audio",
			}
			for path, content := range originals {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			oldFreeLookup := fetchSoundCloudFreeDownloadMetadataFn
			t.Cleanup(func() { fetchSoundCloudFreeDownloadMetadataFn = oldFreeLookup })
			fetchSoundCloudFreeDownloadMetadataFn = func(context.Context, soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
				t.Fatal("skipped track reached the free-download page lookup")
				return soundCloudFreeDownloadMetadata{}, nil
			}
			runner := &execResultRunner{}
			var stdout bytes.Buffer
			syncer := NewSyncer(map[string]Adapter{tc.kind: fakeAdapter{}}, runner, output.NewHumanEmitter(&stdout, &stdout, false, false))
			opts := SyncOptions{
				Plan: tc.plan,
				SelectPlanRows: func(sourceID string, rows []PlanRow) (PlanSelectionResult, error) {
					manifest, err := BuildExecutionManifest(sourceID, rows, []int{1}, DownloadOrderNewestFirst)
					return PlanSelectionResult{Manifest: manifest}, err
				},
			}
			wantLine := "[test-source] Extended Mix (58:49) https://soundcloud.com/artist/extended-mix"
			for run := 1; run <= 2; run++ {
				stdout.Reset()
				result, err := syncer.Sync(context.Background(), cfg, opts)
				if err != nil || result.Succeeded != 1 || result.Failed != 0 || len(result.SkippedLongTracks) != 1 {
					t.Fatalf("run %d: result %+v, error %v", run, result, err)
				}
				if got := stdout.String(); strings.Count(got, wantLine) != 2 || !strings.Contains(got, "Skipped 1 SoundCloud track(s) over 20 minutes") {
					t.Fatalf("run %d: skip missing from run output or summary:\n%s", run, got)
				}
				if run == 2 && tc.name == "standard" {
					t.Logf("CLI output from the second run:\n%s", stdout.String())
				}
			}
			close(lookupCalls)
			var lookedUp []string
			for id := range lookupCalls {
				lookedUp = append(lookedUp, id)
			}
			wantCalls := 0
			if tc.name == "standard" {
				wantCalls = 2
			}
			if !reflect.DeepEqual(lookedUp, []string{"123", "123"}) || len(runner.specs) != wantCalls {
				t.Fatalf("lookups %v, downloader calls %d", lookedUp, len(runner.specs))
			}
			for path, want := range originals {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("%s changed: %q, %v", path, got, err)
				}
			}
			files, err := os.ReadDir(source.TargetDir)
			if err != nil || len(files) != 1 || files[0].Name() != filepath.Base(existingPath) {
				t.Fatalf("unexpected target contents: %v, %v", files, err)
			}
		})
	}
}

func TestSoundCloudLongTrackFilterKeepsBoundaryAndUnknownDurations(t *testing.T) {
	cfg := longTrackTestConfig(t, "scdl")
	cfg.Sources[0].Sync.DownloadOrder = string(DownloadOrderNewestFirst)
	tracks := []soundCloudRemoteTrack{
		{ID: "201", Title: "NA", URL: "https://soundcloud.com/test/long"},
		{ID: "202", URL: "https://soundcloud.com/test/boundary"},
		{ID: "203", URL: "https://soundcloud.com/test/unknown"},
		{ID: "204", URL: "https://soundcloud.com/test/error"},
		{ID: "205", URL: "https://soundcloud.com/test/known-gap"},
		{ID: "206", URL: "https://soundcloud.com/test/state-gap"},
	}
	stubLongTrackListing(t, tracks)
	stubTrackDuration(t, lookupSoundCloudTrackDuration)
	archivePath, err := resolveSoundCloudArchivePath(cfg.Sources[0], cfg.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath, []byte("soundcloud 205\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Defaults.StateDir, cfg.Sources[0].StateFile), []byte("soundcloud 206 missing.m4a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	bin := t.TempDir()
	callsPath := filepath.Join(bin, "lookups")
	t.Setenv("PATH", bin)
	t.Setenv("LOOKUP_LOG", callsPath)
	script := `#!/bin/sh
[ "$1" = "--ignore-config" ] && [ "$2" = "--skip-download" ] || exit 99
for arg do url="$arg"; done
id="${url##*/}"
printf '%s\n' "$id" >> "$LOOKUP_LOG"
case "$id" in
  long)     printf '201\t3601.5\tNA\n';;
  boundary) printf '202\t1200\tBoundary\n';;
  unknown)  printf '203\tNA\tUnknown\n';;
  error)    exit 1;;
  known-gap) printf '205\t2400\tKnown archive gap\n';;
  state-gap) printf '206\t2400\tKnown state gap\n';;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "yt-dlp"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	adapter := &captureSoundCloudExecSource{}
	runner := &execResultRunner{}
	syncer := NewSyncer(map[string]Adapter{"scdl": adapter}, runner, nil)
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
	if err != nil || result.Succeeded != 1 || result.Failed != 0 || len(result.SkippedLongTracks) != 1 {
		t.Fatalf("result %+v, error %v", result, err)
	}
	if got := result.SkippedLongTracks[0].String(); got != "[test-source] 201 (1:00:01) https://soundcloud.com/test/long" {
		t.Fatalf("unexpected SKIP line %q", got)
	}
	if want := []int{2, 3, 4, 5, 6}; len(runner.specs) != 1 || !reflect.DeepEqual(adapter.source.SelectedPlaylistIDs, want) {
		t.Fatalf("selected indices %v, want %v", adapter.source.SelectedPlaylistIDs, want)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil || len(strings.Fields(string(calls))) != 4 || strings.Contains(string(calls), "-gap") {
		t.Fatalf("unexpected lookup calls: %q, %v", calls, err)
	}
}

func TestSoundCloudDurationGuardSkipSucceeds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		noPreflight bool
		appendOnly  bool
		plan        bool
	}{
		{name: "without preflight", noPreflight: true},
		{name: "append only", appendOnly: true},
		{name: "interactive", plan: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := longTrackTestConfig(t, "scdl")
			cfg.Sources[0].Sync.AppendOnly = tc.appendOnly
			stubLongTrackListing(t, []soundCloudRemoteTrack{{ID: "101", Title: "Long Track", URL: "https://soundcloud.com/artist/long-track"}})
			called := make(chan struct{}, 1)
			stubTrackDuration(t, func(context.Context, soundCloudRemoteTrack) (float64, string) {
				called <- struct{}{}
				return 0, ""
			})
			runner := &execResultRunner{result: ExecResult{
				StderrTail: "[download] Long Track does not pass filter (duration<=?1200), skipping ..",
			}}
			syncer := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}}, runner, nil)
			result, err := syncer.Sync(context.Background(), cfg, SyncOptions{
				NoPreflight: tc.noPreflight,
				Plan:        tc.plan,
				SelectPlanRows: func(sourceID string, rows []PlanRow) (PlanSelectionResult, error) {
					manifest, err := BuildExecutionManifest(sourceID, rows, []int{1}, DownloadOrderNewestFirst)
					return PlanSelectionResult{Manifest: manifest}, err
				},
			})
			if err != nil || result.Succeeded != 1 || result.Failed != 0 || len(result.SkippedLongTracks) != 0 || len(runner.specs) != 1 {
				t.Fatalf("result %+v, error %v, downloader calls %d", result, err, len(runner.specs))
			}
			if tc.noPreflight && len(called) != 0 {
				t.Fatal("duration lookup ran without preflight")
			}
			if tc.appendOnly {
				for _, dir := range []string{cfg.Defaults.StateDir, cfg.Sources[0].TargetDir} {
					files, err := os.ReadDir(dir)
					if err != nil || len(files) != 0 {
						t.Fatalf("guard skip left files in %s: %v, %v", dir, files, err)
					}
				}
			}
		})
	}
}

type captureSoundCloudExecSource struct {
	fakeAdapter
	source config.Source
}

func (a *captureSoundCloudExecSource) BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (ExecSpec, error) {
	a.source = source
	return a.fakeAdapter.BuildExecSpec(source, defaults, timeout)
}

func longTrackTestConfig(t *testing.T, kind string) config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Defaults.StateDir = t.TempDir()
	cfg.Sources = []config.Source{{
		ID: "test-source", Type: config.SourceTypeSoundCloud, Enabled: true,
		TargetDir: t.TempDir(), URL: "https://soundcloud.com/artist/likes",
		StateFile: "test.sync.scdl", Adapter: config.AdapterSpec{Kind: kind},
	}}
	return cfg
}

func stubTrackDuration(t *testing.T, lookup func(context.Context, soundCloudRemoteTrack) (float64, string)) {
	t.Helper()
	old := lookupSoundCloudTrackDurationFn
	t.Cleanup(func() { lookupSoundCloudTrackDurationFn = old })
	lookupSoundCloudTrackDurationFn = lookup
}

func stubLongTrackListing(t *testing.T, tracks []soundCloudRemoteTrack) {
	t.Helper()
	old := enumerateSoundCloudTracksFn
	t.Cleanup(func() { enumerateSoundCloudTracksFn = old })
	enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) { return tracks, nil }
}

func TestSoundCloudDurationLookupsStopOnCancellation(t *testing.T) {
	cfg := longTrackTestConfig(t, "scdl")
	tracks := []soundCloudRemoteTrack{
		{ID: "1"}, {ID: "2"}, {ID: "3"}, {ID: "4"}, {ID: "5"}, {ID: "6"},
	}
	stubLongTrackListing(t, tracks)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := make(chan struct{}, len(tracks))
	stubTrackDuration(t, func(ctx context.Context, _ soundCloudRemoteTrack) (float64, string) {
		calls <- struct{}{}
		cancel()
		<-ctx.Done()
		return 0, ""
	})
	runner := &execResultRunner{}
	syncer := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}}, runner, nil)
	result, err := syncer.Sync(ctx, cfg, SyncOptions{})
	if err != ErrInterrupted || !result.Interrupted || result.Failed != 0 || len(runner.specs) != 0 {
		t.Fatalf("result %+v, error %v, downloader calls %d", result, err, len(runner.specs))
	}
	if len(calls) == 0 || len(calls) > soundCloudDurationWorkers {
		t.Fatalf("unexpected lookup count %d", len(calls))
	}
}
