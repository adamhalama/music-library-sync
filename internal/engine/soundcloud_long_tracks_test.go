package engine

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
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
				Plan:          tc.plan,
				FreeDLCapture: tc.plan && tc.kind == "scdl-freedl",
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

func TestSoundCloudFreeDLKnownGapSkipsLongTrackFromPage(t *testing.T) {
	cfg := longTrackTestConfig(t, "scdl-freedl")
	source := cfg.Sources[0]
	pageCalls := make(chan struct{}, 2)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pageCalls <- struct{}{}
		_, _ = w.Write([]byte(`<script>window.__sc_hydration = [{"hydratable":"sound","data":{"id":101,"title":"Extended Mix","duration":1200001,"purchase_url":"https://hypeddit.com/artist/mix"}}];</script>`))
	}))
	defer page.Close()
	stubLongTrackListing(t, []soundCloudRemoteTrack{{ID: "101", URL: page.URL}})
	stubTrackDuration(t, func(context.Context, soundCloudRemoteTrack) (float64, string) {
		t.Error("ran duration probe for known track")
		return 0, ""
	})
	browserDownloadsDir := browserDownloadsDirFn
	t.Cleanup(func() { browserDownloadsDirFn = browserDownloadsDir })
	browserDownloadsDirFn = func() (string, error) {
		t.Fatal("long track reached browser download setup")
		return "", nil
	}
	archivePath, err := resolveSoundCloudArchivePath(source, cfg.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	originals := map[string]string{
		filepath.Join(cfg.Defaults.StateDir, source.StateFile): "soundcloud 101 missing.m4a\r\n",
		archivePath: "soundcloud 101\r\n",
	}
	for path, content := range originals {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	emitter := &captureEventEmitter{}
	syncer := NewSyncer(map[string]Adapter{"scdl-freedl": fakeAdapter{}}, noOpRunner{}, emitter)
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
	want := SoundCloudLongTrack{SourceID: source.ID, ID: "101", Title: "Extended Mix", Duration: 1200.001, URL: page.URL}
	if err != nil || result.Succeeded != 1 || !reflect.DeepEqual(result.SkippedLongTracks, []SoundCloudLongTrack{want}) || len(pageCalls) != 1 {
		t.Fatalf("result %+v, page requests %d, error %v", result, len(pageCalls), err)
	}
	if !hasLongTrackEvent(emitter.events, want) {
		t.Fatal("missing long-track event")
	}
	for path, content := range originals {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != content {
			t.Fatalf("changed %s: %q, %v", path, got, err)
		}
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
			track := soundCloudRemoteTrack{ID: "101", Title: "NA", URL: "https://soundcloud.com/artist/long-track"}
			stubLongTrackListing(t, []soundCloudRemoteTrack{track})
			called := make(chan struct{}, 1)
			stubTrackDuration(t, func(context.Context, soundCloudRemoteTrack) (float64, string) {
				called <- struct{}{}
				return 0, ""
			})
			runner := observerLineRunner{stdoutLines: []string{
				"[download] Downloading item 1 of 1",
				"[download] Long Track does not pass filter (duration<=?1200), skipping ..",
			}}
			emitter := &captureEventEmitter{}
			syncer := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}}, runner, emitter)
			result, err := syncer.Sync(context.Background(), cfg, SyncOptions{
				NoPreflight: tc.noPreflight,
				Plan:        tc.plan,
				SelectPlanRows: func(sourceID string, rows []PlanRow) (PlanSelectionResult, error) {
					manifest, err := BuildExecutionManifest(sourceID, rows, []int{1}, DownloadOrderNewestFirst)
					return PlanSelectionResult{Manifest: manifest}, err
				},
			})
			var want []SoundCloudLongTrack
			if !tc.noPreflight {
				want = []SoundCloudLongTrack{{SourceID: cfg.Sources[0].ID, ID: track.ID, Title: "Long Track", URL: track.URL}}
			}
			if err != nil || result.Succeeded != 1 || result.Failed != 0 || !reflect.DeepEqual(result.SkippedLongTracks, want) {
				t.Fatalf("result %+v, error %v", result, err)
			}
			if len(want) > 0 && !hasLongTrackEvent(emitter.events, want[0]) {
				t.Fatal("missing long-track event")
			}
			var skips int
			for _, event := range emitter.events {
				if event.Event == output.EventTrackSkip {
					skips++
					if event.Details["reason"] != "over 20:00" || (len(want) > 0 && event.Details["track_id"] != track.ID) {
						t.Fatalf("wrong track skip: %+v", event)
					}
				}
			}
			if skips != 1 {
				t.Fatalf("emitted %d track skips, want 1", skips)
			}
			if tc.noPreflight && len(called) != 0 {
				t.Fatal("duration lookup ran without preflight")
			}
			if tc.appendOnly {
				source := cfg.Sources[0]
				files, err := os.ReadDir(source.TargetDir)
				if err != nil || len(files) != 0 {
					t.Fatalf("guard skip left files in %s: %v, %v", source.TargetDir, files, err)
				}
				archivePath, err := resolveSoundCloudArchivePath(source, cfg.Defaults)
				if err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{archivePath, filepath.Join(cfg.Defaults.StateDir, source.StateFile)} {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatalf("guard skip should leave %s absent: %v", path, err)
					}
				}
			}
		})
	}
}

func hasLongTrackEvent(events []output.Event, want SoundCloudLongTrack) bool {
	for _, event := range events {
		if track, ok := event.Details["track"].(SoundCloudLongTrack); event.Event == output.EventSoundCloudLongTrack && ok && track == want {
			return true
		}
	}
	return false
}

func TestSoundCloudDurationRejectionsAfterFailedLookup(t *testing.T) {
	for _, tc := range []struct {
		name        string
		filter      string
		extraArgs   []string
		flatTitle   string
		metadata    string
		wantSeconds float64
	}{
		{
			name: "no-playlist", filter: "!playlist_uploader & duration<=?1200",
			extraArgs: []string{"--no-playlist"}, flatTitle: "Long Track",
			metadata: "1500", wantSeconds: 1500,
		},
		{
			name: "custom filter rejects duration", filter: "like_count>?100 & duration<=?1200",
			extraArgs: []string{"--yt-dlp-args", "--match-filter 'like_count>?100'"}, flatTitle: "Long Track",
			metadata: "1500", wantSeconds: 1500,
		},
		{
			name: "custom filter rejects short track", filter: "like_count>?100 & duration<=?1200",
			extraArgs: []string{"--yt-dlp-args", "--match-filter 'like_count>?100'"}, flatTitle: "Long Track",
			metadata: "1200",
		},
		{
			name: "custom filter rejects track with unknown duration", filter: "like_count>?100 & duration<=?1200",
			extraArgs: []string{"--yt-dlp-args", "--match-filter 'like_count>?100'"}, flatTitle: "Long Track",
		},
		{
			name: "private playlist position", filter: "duration<=?1200", flatTitle: "NA",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := longTrackTestConfig(t, "scdl")
			cfg.Sources[0].Adapter.ExtraArgs = tc.extraArgs
			if tc.flatTitle == "NA" {
				cfg.Sources[0].URL = "https://soundcloud.com/artist/sets/private"
			}
			source := cfg.Sources[0]
			track := soundCloudRemoteTrack{ID: "101", Title: tc.flatTitle, URL: "https://soundcloud.com/artist/long-track"}
			stubLongTrackListing(t, []soundCloudRemoteTrack{{ID: "100", Title: "Existing"}, track})
			stubTrackDuration(t, func(context.Context, soundCloudRemoteTrack) (float64, string) { return 0, "" })
			archivePath, err := resolveSoundCloudArchivePath(source, cfg.Defaults)
			if err != nil {
				t.Fatal(err)
			}
			originals := map[string]string{
				filepath.Join(cfg.Defaults.StateDir, source.StateFile): "soundcloud 100 Existing.m4a\n",
				archivePath: "soundcloud 100\n",
				filepath.Join(source.TargetDir, "Existing.m4a"): "existing audio",
			}
			for path, content := range originals {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runner := observerLineRunner{stderrLines: []string{
				"[download] Downloading item 2 of 2",
				"[download] Long Track does not pass filter (" + tc.filter + "), skipping ..",
			}}
			if tc.metadata != "" {
				runner.stdoutLines = []string{soundCloudFilterMetadataPrefix + "2\t101\t" + tc.metadata + "\t\"Long Track\""}
			}
			emitter := &captureEventEmitter{}
			syncer := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}}, runner, emitter)
			result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
			if err != nil || result.Succeeded != 1 || result.Failed != 0 {
				t.Fatalf("result %+v, error %v", result, err)
			}
			want := SoundCloudLongTrack{SourceID: source.ID, ID: track.ID, Title: "Long Track", URL: track.URL, Duration: tc.wantSeconds}
			if tc.wantSeconds > 0 || tc.flatTitle == "NA" {
				if !reflect.DeepEqual(result.SkippedLongTracks, []SoundCloudLongTrack{want}) ||
					!hasLongTrackEvent(emitter.events, want) || !strings.Contains(strings.Join(result.LongTrackSummaryLines(), "\n"), want.String()) {
					t.Fatalf("missing long-track report: %+v", result.SkippedLongTracks)
				}
			} else if len(result.LongTrackSummaryLines()) != 0 || hasLongTrackEvent(emitter.events, want) {
				t.Fatalf("reported a long-track skip: %+v", result.SkippedLongTracks)
			}
			for path, content := range originals {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != content {
					t.Fatalf("changed %s: %q, %v", path, got, err)
				}
			}
			files, err := os.ReadDir(source.TargetDir)
			if err != nil || len(files) != 1 {
				t.Fatalf("unexpected target contents: %v, %v", files, err)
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
