package engine

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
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

func TestSoundCloudStagesReconciliationWithNoPlannedDownloads(t *testing.T) {
	const longID = "123"
	for _, tc := range []struct {
		name        string
		skipLong    bool
		dryRun      bool
		completedID string
	}{
		{name: "duration changed during reconciliation", skipLong: true, completedID: longID},
		{name: "new track appeared during reconciliation", skipLong: true, completedID: "789"},
		{name: "up to date"},
		{name: "dry run", skipLong: true, dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := longTrackTestConfig(t, "scdl")
			source := cfg.Sources[0]
			var tracks []soundCloudRemoteTrack
			if tc.skipLong {
				tracks = []soundCloudRemoteTrack{{ID: longID, Title: "Extended Mix", URL: "https://soundcloud.com/artist/extended-mix"}}
			}
			stubLongTrackListing(t, tracks)
			stubTrackDuration(t, func(_ context.Context, track soundCloudRemoteTrack) (float64, string) {
				return 1201, track.Title
			})

			adapter := &captureSoundCloudExecSource{}
			target := stageTestCanonical(t, source.TargetDir)
			final := filepath.Join(target, "track.m4a")
			calls := 0
			runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
				calls++
				if tc.completedID == "" {
					t.Fatal("scdl ran without downloads to reconcile")
				}
				staged := adapter.source
				index := slices.Index(spec.Args, "--path")
				if staged.DownloadStageDir == "" || index < 0 || index+1 == len(spec.Args) {
					t.Fatalf("reconciliation ran without staging: stage %q, args %v", staged.DownloadStageDir, spec.Args)
				}
				dir := spec.Args[index+1]
				if dir != staged.DownloadStageDir || filepath.Dir(dir) != target || !strings.HasPrefix(filepath.Base(dir), ".udl-stage-") {
					t.Fatalf("unexpected download path %q for stage %q", dir, staged.DownloadStageDir)
				}
				audio := filepath.Join(dir, "track.m4a")
				stageTestWrite(t, audio, "audio")
				stageTestWrite(t, staged.DownloadArchivePath, "soundcloud "+tc.completedID+"\n")
				stageTestWrite(t, filepath.Join(dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", tc.completedID, audio))
				stageTestAbsent(t, final)
				return ExecResult{}
			})
			events := &captureEventEmitter{}
			syncer := NewSyncer(map[string]Adapter{"scdl": adapter}, runner, events)
			result, err := syncer.Sync(context.Background(), cfg, SyncOptions{DryRun: tc.dryRun})
			if err != nil || result.Succeeded != 1 || result.Failed != 0 {
				t.Fatalf("sync failed: %+v, %v, events: %+v", result, err, events.events)
			}
			if !stageTestEvent(events.events, output.LevelInfo, "planned=0") || len(result.SkippedLongTracks) != len(tracks) {
				t.Fatalf("expected zero planned downloads and %d skips: %+v, events: %+v", len(tracks), result, events.events)
			}
			assertNoDownloadStages(t, target)
			if tc.completedID == "" {
				if calls != 0 || adapter.source.DownloadStageDir != "" {
					t.Fatalf("unexpected downloader calls %d or stage %q", calls, adapter.source.DownloadStageDir)
				}
				stageTestAbsent(t, final)
				return
			}
			if calls != 1 || stageTestRead(t, final) != "audio" {
				t.Fatalf("expected one reconciliation run and published audio, got %d calls", calls)
			}
			statePath := filepath.Join(cfg.Defaults.StateDir, source.StateFile)
			if got, want := stageTestRead(t, statePath), "soundcloud "+tc.completedID+" "+final+"\n"; got != want {
				t.Fatalf("sync state = %q, want %q", got, want)
			}
		})
	}
}

func TestSoundCloudReconciliationRedactsUnplannedTrackSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	const playlistURL = "https://soundcloud.com/artist/sets/mix/s-PLAYLIST"
	const publicURL = "https://soundcloud.com/artist/likes"
	const longURL = "https://soundcloud.com/artist/extended-mix/s-TRACK"
	unreadableURL := "https://soundcloud.com/artist/extended-mix?secret_token=%" + strings.Repeat("25", 8) + "73-TRACK"
	long := soundCloudRemoteTrack{ID: "123", Title: "Extended Mix", URL: longURL}
	unreadable := soundCloudRemoteTrack{ID: "123", Title: "Extended Mix", URL: unreadableURL}
	short := soundCloudRemoteTrack{ID: "456", Title: "Short", URL: "https://soundcloud.com/artist/short"}
	planOptions := SyncOptions{Plan: true, SelectPlanRows: func(sourceID string, rows []PlanRow) (PlanSelectionResult, error) {
		manifest, err := BuildExecutionManifest(sourceID, rows, []int{1, 2}, DownloadOrderNewestFirst)
		return PlanSelectionResult{Manifest: manifest}, err
	}}
	for _, tc := range []struct {
		name       string
		url        string
		tracks     []soundCloudRemoteTrack
		incomplete bool
		opts       SyncOptions
		hidden     bool
	}{
		{name: "private playlist", url: playlistURL, tracks: []soundCloudRemoteTrack{long}},
		{name: "public list", url: publicURL, tracks: []soundCloudRemoteTrack{long}},
		{name: "unreadable token", url: playlistURL, tracks: []soundCloudRemoteTrack{unreadable}, hidden: true},
		{name: "plan", url: playlistURL, tracks: []soundCloudRemoteTrack{long, short}, opts: planOptions},
		{name: "plan from an incomplete list", url: playlistURL, tracks: []soundCloudRemoteTrack{unreadable, short}, incomplete: true, opts: planOptions, hidden: true},
		{name: "public list with missing links", url: publicURL, tracks: []soundCloudRemoteTrack{short, {ID: "457", Title: "No link", URL: "NA"}, {ID: "458", Title: "Empty link"}}},
		{name: "public list with an API link", url: publicURL, tracks: []soundCloudRemoteTrack{short, {ID: "457", Title: "API", URL: "https://api.soundcloud.com/tracks/457"}}},
		{name: "incomplete public list", url: publicURL, tracks: []soundCloudRemoteTrack{short}, incomplete: true},
		// yt-dlp can omit a track without a warning. The failed run ends before
		// udl compares the list with the source's membership.
		{name: "silently incomplete public list", url: publicURL, tracks: []soundCloudRemoteTrack{short}},
		{name: "plan from an incomplete public list", url: publicURL, tracks: []soundCloudRemoteTrack{{ID: "455", Title: "Other", URL: "https://soundcloud.com/artist/other"}, short}, incomplete: true, opts: planOptions},
		{name: "no preflight", url: playlistURL, opts: SyncOptions{NoPreflight: true}},
		{name: "public list without preflight", url: publicURL, opts: SyncOptions{NoPreflight: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep the user's SoundCloud sign-in out of the test.
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			cfg := longTrackTestConfig(t, "scdl")
			cfg.Sources[0].URL = tc.url
			stubLongTrackListing(t, tc.tracks)
			if tc.incomplete {
				enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
					return tc.tracks, errIncompleteSoundCloudList
				}
			}
			stubTrackDuration(t, func(_ context.Context, track soundCloudRemoteTrack) (float64, string) {
				if track.ID == long.ID {
					return 1201, track.Title
				}
				return 60, track.Title
			})

			var stdout, stderr, jsonOutput bytes.Buffer
			adapter := &captureSoundCloudExecSource{}
			calls := 0
			// The real runner streams a failed reconciliation's output.
			runner := stageTestRunner(func(ctx context.Context, spec ExecSpec) ExecResult {
				calls++
				if adapter.source.URL != tc.url {
					t.Errorf("execution URL changed: %q", adapter.source.URL)
				}
				spec.Bin = "/bin/sh"
				spec.Args = []string{"-c", "echo 'token s-TRACK'; echo 'token %73%2DTRACK'; echo 'token+s-TRACK (`s-TRACK`)'; echo 'token %2573%252DTRACK from s-PLAYLIST' >&2; printf '%s\\n' 'esc \\x1b[31ms-TRACK\\x1b[0m' 'json \\u001b[31ms-TRACK\\u001b[0m'; printf 'colon \\033[38:5:1ms-TRACK\\033[0m\\n'; exit 23"}
				return NewSubprocessRunner(nil, &stdout, &stderr).Run(ctx, spec)
			})
			syncer := NewSyncer(map[string]Adapter{"scdl": adapter}, runner, output.NewJSONEmitter(&jsonOutput))
			result, err := syncer.Sync(context.Background(), cfg, tc.opts)
			if err != nil || result.Failed != 1 || calls != 1 {
				t.Fatalf("expected one failed run, got %+v, %v, %d calls: %s", result, err, calls, jsonOutput.String())
			}
			log, err := os.ReadFile(filepath.Join(cfg.Defaults.StateDir, "sync-failures.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			want := "token s-REDACTED"
			if tc.hidden {
				want = output.HiddenText
			}
			for name, data := range map[string]string{"stdout": stdout.String(), "stderr": stderr.String(), "JSON": jsonOutput.String(), "failure log": string(log)} {
				if strings.Contains(data, "TRACK") || strings.Contains(data, "PLAYLIST") || !strings.Contains(data, want) {
					t.Errorf("unexpected %s: %s", name, data)
				}
			}
		})
	}
}

func TestPublicListKeepsKnownNames(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := longTrackTestConfig(t, "scdl")
	stubLongTrackListing(t, []soundCloudRemoteTrack{{ID: "456", Title: "Short", URL: "https://soundcloud.com/artist/s-house"}})
	stubTrackDuration(t, func(_ context.Context, track soundCloudRemoteTrack) (float64, string) { return 60, track.Title })
	runner := &execResultRunner{result: ExecResult{ExitCode: 23}}
	if _, err := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}}, runner, nil).Sync(context.Background(), cfg, SyncOptions{}); err != nil || len(runner.specs) != 1 {
		t.Fatalf("expected one run, got %d, %v", len(runner.specs), err)
	}
	for _, line := range []string{
		"[soundcloud] artist/s-house: Downloading", "GET https://soundcloud.com/artist/s-house", "[download] Destination: tracks-1.mp3",
		"[soundcloud] Logging in", "WARNING: " + soundCloudGuestFallback,
	} {
		if got := runner.specs[0].RedactOutput(line); got != line {
			t.Errorf("redacted known public text %q: %q", line, got)
		}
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
[ "$1" = "--ignore-config" ] && [ "$2" = "--no-cache-dir" ] && [ "$3" = "--skip-download" ] || exit 99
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
	if err != nil || len(strings.Fields(string(calls))) != 6 || strings.Count(string(calls), "unknown\n") != 2 ||
		strings.Count(string(calls), "error\n") != 2 || strings.Contains(string(calls), "-gap") {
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
		filter      string
		wantTitle   string
	}{
		{name: "without preflight", noPreflight: true, filter: "duration<=?1200"},
		{name: "append only", appendOnly: true, filter: "duration<=?1200", wantTitle: "Long Track"},
		{name: "interactive", plan: true, filter: "duration<=?1200", wantTitle: "Long Track"},
		{name: "combined filter", appendOnly: true, filter: "like_count > 100 & duration<=?1200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := longTrackTestConfig(t, "scdl")
			cfg.Sources[0].Sync.AppendOnly = tc.appendOnly
			track := soundCloudRemoteTrack{ID: "101", Title: "NA", URL: "https://soundcloud.com/artist/long-track"}
			stubLongTrackListing(t, []soundCloudRemoteTrack{track})
			called := make(chan struct{}, 2)
			stubTrackDuration(t, func(context.Context, soundCloudRemoteTrack) (float64, string) {
				called <- struct{}{}
				return 0, ""
			})
			runner := observerLineRunner{stdoutLines: []string{
				"[download] Downloading item 1 of 1",
				"[download] Long Track does not pass filter (" + tc.filter + "), skipping ..",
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
			wantSkipped := 0
			if tc.wantTitle != "" {
				wantSkipped = 1
			}
			if err != nil || result.Succeeded != 1 || result.Failed != 0 || len(result.SkippedLongTracks) != wantSkipped {
				t.Fatalf("result %+v, error %v", result, err)
			}
			wantCalls := 2
			if tc.noPreflight {
				wantCalls = 0
			}
			if len(called) != wantCalls {
				t.Fatalf("duration lookup calls %d, want %d", len(called), wantCalls)
			}
			if wantSkipped == 1 {
				want := SoundCloudLongTrack{SourceID: cfg.Sources[0].ID, ID: track.ID, Title: tc.wantTitle, URL: track.URL}
				if result.SkippedLongTracks[0] != want || !hasLongTrackEvent(emitter.events, want) {
					t.Fatalf("skipped tracks %+v, want %+v and its event", result.SkippedLongTracks, want)
				}
				if got := result.SkippedLongTracks[0].String(); got != "[test-source] Long Track (over 20:00) "+track.URL {
					t.Fatalf("unexpected skip text %q", got)
				}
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

func TestSoundCloudRetriesUnresolvedDurationAfterDownload(t *testing.T) {
	for _, tc := range []struct {
		name       string
		extraArgs  []string
		flatTitle  string
		duration   float64
		writeTo    string
		breakRun   bool
		appendOnly bool
	}{
		{name: "no playlist", extraArgs: []string{"--no-playlist"}, flatTitle: "Flat title", duration: 2400},
		{name: "custom filter", extraArgs: []string{"--yt-dlp-args", "--match-filter 'like_count > 100'"}, flatTitle: "Flat title", duration: 2400},
		{name: "unknown flat title", flatTitle: "NA", duration: 2400},
		{name: "append only duplicate ID", flatTitle: "Flat title", duration: 2400, appendOnly: true},
		{name: "retry at limit", duration: 1200},
		{name: "retry failed"},
		{name: "downloaded in state", duration: 2400, writeTo: "state"},
		{name: "downloaded in archive on graceful break", duration: 2400, writeTo: "archive", breakRun: true},
		{name: "downloaded in custom archive", extraArgs: []string{"--yt-dlp-args", "--download-archive 'custom archive.txt'"}, duration: 2400, writeTo: "custom archive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := longTrackTestConfig(t, "scdl")
			source := &cfg.Sources[0]
			source.Adapter.ExtraArgs = tc.extraArgs
			source.Sync.AppendOnly = tc.appendOnly
			track := soundCloudRemoteTrack{ID: "101", Title: tc.flatTitle, URL: "https://soundcloud.com/artist/track"}
			stubLongTrackListing(t, []soundCloudRemoteTrack{track, track})
			archivePath, err := resolveSoundCloudArchivePath(*source, cfg.Defaults)
			if err != nil {
				t.Fatal(err)
			}
			statePath := filepath.Join(cfg.Defaults.StateDir, source.StateFile)
			wantFiles := map[string]string{statePath: "placeholder state\r\n", archivePath: "placeholder archive\r\n"}
			for path, content := range wantFiles {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			resolvedArchive, err := filepath.EvalSymlinks(archivePath)
			if err != nil {
				t.Fatal(err)
			}
			resolvedTarget, err := filepath.EvalSymlinks(source.TargetDir)
			if err != nil {
				t.Fatal(err)
			}

			calls := 0
			ran := false
			stubTrackDuration(t, func(_ context.Context, candidate soundCloudRemoteTrack) (float64, string) {
				calls++
				if candidate != track {
					t.Errorf("looked up %+v, want %+v", candidate, track)
				}
				if !ran {
					return 0, ""
				}
				return tc.duration, "Lookup title"
			})
			adapter := &captureSoundCloudExecSource{}
			runner := soundCloudDurationTestRunner(func() ExecResult {
				ran = true
				if tc.writeTo != "" {
					staged := adapter.source
					if staged.TargetDir != source.TargetDir || staged.DownloadStageDir == "" || staged.DownloadArchivePath == resolvedArchive || filepath.Dir(staged.DownloadArchivePath) != staged.DownloadStageDir {
						t.Fatalf("unexpected cwd %q, stage %q or archive %q", staged.TargetDir, staged.DownloadStageDir, staged.DownloadArchivePath)
					}
					stagedAudio := filepath.Join(staged.DownloadStageDir, "track.m4a")
					stageTestWrite(t, stagedAudio, "audio")
					stageTestWrite(t, filepath.Join(staged.DownloadStageDir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", track.ID, stagedAudio))
					wantFiles[archivePath] += "soundcloud 101\n"
					if tc.writeTo == "state" {
						stageTestWrite(t, staged.StateFile, wantFiles[statePath]+"soundcloud 101 "+stagedAudio+"\n")
					} else {
						stageTestWrite(t, staged.DownloadArchivePath, wantFiles[archivePath])
					}
					wantFiles[statePath] = "placeholder state\r\nsoundcloud 101 " + filepath.Join(resolvedTarget, "track.m4a") + "\n"
				}
				if tc.breakRun {
					return ExecResult{ExitCode: 1, StderrTail: "ExistingVideoReached"}
				}
				if tc.appendOnly {
					return ExecResult{StdoutTail: "[download] Rejection title does not pass filter (duration<=?1200), skipping .."}
				}
				return ExecResult{ExitCode: 0}
			})
			emitter := &captureEventEmitter{}
			syncer := NewSyncer(map[string]Adapter{"scdl": adapter}, runner, emitter)
			result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
			if err != nil || result.Succeeded != 1 || result.Failed != 0 || !ran {
				t.Fatalf("result %+v, error %v, downloader ran %t", result, err, ran)
			}

			wantCalls := 2
			if tc.writeTo != "" {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("duration lookup calls %d, want %d", calls, wantCalls)
			}
			var want []SoundCloudLongTrack
			if tc.duration > SoundCloudMaxTrackSeconds && tc.writeTo == "" {
				title := tc.flatTitle
				if title == "NA" {
					title = "Lookup title"
				}
				want = []SoundCloudLongTrack{{SourceID: source.ID, ID: track.ID, Title: title, URL: track.URL, Duration: tc.duration}}
				if !hasLongTrackEvent(emitter.events, want[0]) {
					t.Fatal("missing long-track event")
				}
			}
			if !reflect.DeepEqual(result.SkippedLongTracks, want) {
				t.Fatalf("skipped tracks %+v, want %+v", result.SkippedLongTracks, want)
			}
			for path, content := range wantFiles {
				if got, err := os.ReadFile(path); err != nil || string(got) != content {
					t.Fatalf("unexpected %s: %q, %v", path, got, err)
				}
			}
		})
	}
}

func TestSoundCloudStagedCancellationDuringDurationRetryPreservesDownloads(t *testing.T) {
	cfg := longTrackTestConfig(t, "scdl")
	cfg.Defaults.ContinueOnError = true
	source := &cfg.Sources[0]
	source.Sync.DownloadOrder = string(DownloadOrderNewestFirst)
	second := *source
	second.ID = "next-source"
	second.StateFile = "next.sync.scdl"
	cfg.Sources = append(cfg.Sources, second)

	stubLongTrackListing(t, []soundCloudRemoteTrack{
		{ID: "101", Title: "Downloaded", URL: "https://soundcloud.com/artist/downloaded"},
		{ID: "102", Title: "Unresolved", URL: "https://soundcloud.com/artist/unresolved"},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runs := 0
	stubTrackDuration(t, func(_ context.Context, track soundCloudRemoteTrack) (float64, string) {
		if runs > 0 {
			if track.ID != "102" {
				t.Errorf("retried downloaded track %s", track.ID)
			}
			cancel()
		}
		return 0, ""
	})
	adapter := &captureSoundCloudExecSource{}
	archivePath, err := resolveSoundCloudArchivePath(*source, cfg.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	audioPath := filepath.Join(source.TargetDir, "Downloaded.m4a")
	runner := soundCloudDurationTestRunner(func() ExecResult {
		runs++
		staged := adapter.source
		if staged.StateFile == source.StateFile || staged.DownloadStageDir == "" {
			t.Fatal("expected staged audio and sync state")
		}
		stagedAudio := filepath.Join(staged.DownloadStageDir, "Downloaded.m4a")
		stageTestWrite(t, stagedAudio, "audio")
		stageTestWrite(t, staged.StateFile, "soundcloud 101 "+stagedAudio+"\n")
		stageTestWrite(t, staged.DownloadArchivePath, "soundcloud 101\n")
		stageTestWrite(t, filepath.Join(staged.DownloadStageDir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", "101", stagedAudio))
		return ExecResult{ExitCode: 0}
	})
	syncer := NewSyncer(map[string]Adapter{"scdl": adapter}, runner, nil)
	result, err := syncer.Sync(ctx, cfg, SyncOptions{})
	if err != ErrInterrupted || !result.Interrupted || result.Attempted != 1 || result.Succeeded != 0 || result.Failed != 0 || runs != 1 {
		t.Fatalf("result %+v, error %v, downloader calls %d", result, err, runs)
	}
	if got, err := os.ReadFile(audioPath); err != nil || string(got) != "audio" {
		t.Errorf("published audio: %q, %v", got, err)
	}
	statePath := filepath.Join(cfg.Defaults.StateDir, source.StateFile)
	if got, err := os.ReadFile(statePath); err != nil || string(got) != "soundcloud 101 "+stageTestCanonical(t, audioPath)+"\n" {
		t.Errorf("state path: %q, %v", got, err)
	}
	if got, err := os.ReadFile(archivePath); err != nil || string(got) != "soundcloud 101\n" {
		t.Errorf("archive: %q, %v", got, err)
	}
	assertNoDownloadStages(t, source.TargetDir)
}

type soundCloudDurationTestRunner func() ExecResult

func (r soundCloudDurationTestRunner) Run(context.Context, ExecSpec) ExecResult {
	return r()
}

func hasLongTrackEvent(events []output.Event, want SoundCloudLongTrack) bool {
	for _, event := range events {
		if track, ok := event.Details["track"].(SoundCloudLongTrack); event.Event == output.EventSoundCloudLongTrack && ok && track == want {
			return true
		}
	}
	return false
}

type captureSoundCloudExecSource struct {
	fakeAdapter
	source config.Source
}

func (a *captureSoundCloudExecSource) BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (ExecSpec, error) {
	a.source = source
	spec, err := a.fakeAdapter.BuildExecSpec(source, defaults, timeout)
	if source.DownloadStageDir != "" {
		spec.Args = append(spec.Args, "--path", source.DownloadStageDir)
	}
	return spec, err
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
