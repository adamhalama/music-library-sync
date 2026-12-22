package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
)

type stageTestRunner func(context.Context, ExecSpec) ExecResult

func (r stageTestRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	return r(ctx, spec)
}

func assertNoDownloadStages(t *testing.T, target string) {
	t.Helper()
	stages, err := filepath.Glob(filepath.Join(target, ".udl-stage-*"))
	if err != nil || len(stages) > 0 {
		t.Fatalf("staging directories remain: %v, %v", stages, err)
	}
}

func stageTestWrite(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func stageTestRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func stageTestAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be absent: %v", path, err)
	}
}

func stageTestEvent(events []output.Event, level output.Level, contains string) bool {
	for _, event := range events {
		if event.Level == level && strings.Contains(event.Message, contains) {
			return true
		}
	}
	return false
}

func stageTestCanonical(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestDeemixDownloadStaging(t *testing.T) {
	const trackID = "9abc234def"
	const nextTrackID = "8abc234def"
	for _, test := range []struct {
		name           string
		result         ExecResult
		clash          bool
		emptyClash     bool
		cancel         bool
		wholeURL       bool
		noMedia        bool
		emptyMedia     bool
		publishFailure bool
	}{
		{name: "complete"},
		{name: "failure", result: ExecResult{ExitCode: 1}},
		{name: "reported failure", result: ExecResult{StdoutTail: "Enter your ARL:"}},
		{name: "interrupt", cancel: true},
		{name: "clash continues playlist", clash: true},
		{name: "empty destination", clash: true, emptyClash: true},
		{name: "whole URL fallback", wholeURL: true},
		{name: "whole URL fallback with clash", wholeURL: true, clash: true},
		{name: "whole URL fallback with publication failure", wholeURL: true, publishFailure: true},
		{name: "no media", noMedia: true},
		{name: "empty media", emptyMedia: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			target, stateDir := syncerTestDirs(t, root, "deemix")
			runtimeDir := filepath.Join(root, "runtime")
			stageTestWrite(t, filepath.Join(runtimeDir, "config", ".arl"), "test ARL")
			withSpotifyDeemixPlanStubs(t, nil)
			source := config.Source{
				ID: "sample", Type: config.SourceTypeSpotify, TargetDir: target, Enabled: true,
				URL: spotifyTrackURL(trackID), StateFile: "sample.sync.spotify",
				DeemixRuntimeDir: runtimeDir, Adapter: config.AdapterSpec{Kind: "deemix"},
			}
			if test.wholeURL || test.clash {
				source.URL = "https://open.spotify.com/playlist/playlistID"
				original := enumerateSpotifyViaPageFn
				t.Cleanup(func() { enumerateSpotifyViaPageFn = original })
				enumerateSpotifyViaPageFn = func(context.Context, string) ([]spotifyRemoteTrack, error) {
					if test.wholeURL {
						return nil, errors.New("page unavailable")
					}
					return []spotifyRemoteTrack{
						{ID: trackID, Title: "First track"},
						{ID: nextTrackID, Title: "Next track"},
					}, nil
				}
			}
			cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}, Sources: []config.Source{source}}
			rel := filepath.Join("Artist", "Album", "track.flac")
			final := filepath.Join(target, rel)
			nextRel := filepath.Join("Artist", "Album", "next.flac")
			existing := "existing audio"
			if test.emptyClash {
				existing = ""
			}
			if test.clash {
				stageTestWrite(t, final, existing)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
				if spec.Dir != runtimeDir || !strings.HasPrefix(spec.Args[2], filepath.Join(stageTestCanonical(t, target), ".udl-stage-sample-")) {
					t.Fatalf("incorrect runtime and staging paths: %+v", spec)
				}
				if spec.Args[0] == spotifyTrackURL(nextTrackID) {
					stageTestWrite(t, filepath.Join(spec.Args[2], nextRel), "next track bytes")
					return ExecResult{}
				}
				if test.publishFailure {
					stageTestWrite(t, filepath.Join(target, "Blocked"), "blocking file")
					stageTestWrite(t, filepath.Join(spec.Args[2], "Blocked", "bad.flac"), "bad download bytes")
				}
				if test.emptyMedia {
					stageTestWrite(t, filepath.Join(spec.Args[2], rel), "")
				} else if !test.noMedia {
					stageTestWrite(t, filepath.Join(spec.Args[2], rel), "download bytes")
				}
				stageTestWrite(t, filepath.Join(spec.Args[2], "Artist", "Album", "track.lrc"), "lyrics")
				stageTestWrite(t, filepath.Join(spec.Args[2], "Artist", "Album", "track.flac.part"), "temporary")
				if !test.clash {
					stageTestAbsent(t, final)
				}
				if test.cancel {
					cancel()
				}
				return test.result
			})
			events := &captureEventEmitter{}
			syncer := NewSyncer(map[string]Adapter{"deemix": fakeDeemixAdapter{}}, runner, events)
			result, err := syncer.Sync(ctx, cfg, SyncOptions{NoPreflight: true})
			statePath := filepath.Join(stateDir, source.StateFile)
			assertNoDownloadStages(t, target)
			stageTestAbsent(t, final+".part")

			switch {
			case test.publishFailure:
				if result.Failed != 1 || result.Succeeded != 0 || err != nil || stageTestRead(t, final) != "download bytes" {
					t.Fatalf("expected publication failure after preserving successful media: %+v, %v, %+v", result, err, events.events)
				}
				if !stageTestEvent(events.events, output.LevelError, "bad.flac") {
					t.Fatalf("expected publication error: %+v", events.events)
				}
				if got := stageTestRead(t, filepath.Join(target, "Blocked")); got != "blocking file" {
					t.Fatalf("blocked destination changed: %q", got)
				}
				stageTestAbsent(t, statePath)
			case test.clash:
				if result.Succeeded != 1 || result.Failed != 0 || err != nil || stageTestRead(t, final) != existing {
					t.Fatalf("unexpected clash result: %+v, %v, %+v", result, err, events.events)
				}
				if test.emptyClash && !stageTestEvent(events.events, output.LevelWarn, "empty destination") {
					t.Fatal("expected a warning about the empty destination")
				}
				if test.wholeURL {
					stageTestAbsent(t, statePath)
					break
				}
				if !stageTestEvent(events.events, output.LevelWarn, fmt.Sprintf("First track: destination already exists: %q", stageTestCanonical(t, final))) {
					t.Fatal("clash warning did not identify the track and destination")
				}
				if stageTestRead(t, filepath.Join(target, nextRel)) != "next track bytes" {
					t.Fatal("second track was not published")
				}
				state, err := parseSpotifySyncState(statePath)
				_, firstRecorded := state.KnownIDs[trackID]
				if err != nil || firstRecorded || state.Entries[nextTrackID].LocalPath != filepath.ToSlash(nextRel) {
					t.Fatalf("expected state for the second track only: %+v, %v", state, err)
				}
				if !slices.ContainsFunc(events.events, func(event output.Event) bool {
					return event.Event == output.EventSourceFinished && event.Details["skipped_clash"] == 1
				}) {
					t.Fatal("expected one skipped clash in the source summary")
				}
			case test.noMedia || test.emptyMedia:
				if result.Failed != 1 || err != nil || !stageTestEvent(events.events, output.LevelError, "deemix did not publish a media file") {
					t.Fatalf("expected failure without media: %+v, %v", result, err)
				}
				stageTestAbsent(t, final)
				stageTestAbsent(t, filepath.Join(filepath.Dir(final), "track.lrc"))
				stageTestAbsent(t, statePath)
			case test.cancel:
				if !errors.Is(err, ErrInterrupted) || !result.Interrupted {
					t.Fatalf("expected interrupt: %+v, %v", result, err)
				}
				stageTestAbsent(t, final)
				stageTestAbsent(t, statePath)
			case test.result.ExitCode != 0 || test.result.StdoutTail != "":
				if result.Failed != 1 || err != nil {
					t.Fatalf("expected failure: %+v, %v", result, err)
				}
				stageTestAbsent(t, final)
				stageTestAbsent(t, statePath)
				stageTestAbsent(t, filepath.Join(filepath.Dir(final), "track.lrc"))
			default:
				if result.Succeeded != 1 || err != nil || stageTestRead(t, final) != "download bytes" {
					t.Fatalf("expected successful publication: %+v, %v", result, err)
				}
				if stageTestRead(t, filepath.Join(filepath.Dir(final), "track.lrc")) != "lyrics" {
					t.Fatal("lyrics were not published")
				}
				if test.wholeURL {
					stageTestAbsent(t, statePath)
				} else {
					state, err := parseSpotifySyncState(statePath)
					if err != nil || state.Entries[trackID].LocalPath != filepath.ToSlash(rel) {
						t.Fatalf("state did not record final path: %+v, %v", state, err)
					}
				}
			}
		})
	}
}

func TestBrowserDownloadStaging(t *testing.T) {
	for _, mode := range []string{"complete", "interrupt", "clash during tagging"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			target, stateDir := syncerTestDirs(t, root, "browser")
			download := filepath.Join(root, "browser", "track.wav")
			stageTestWrite(t, download, "browser audio")
			final := filepath.Join(target, filepath.Base(download))
			originalEnumerate := enumerateSoundCloudTracksFn
			originalFetch := fetchSoundCloudFreeDownloadMetadataFn
			originalApply := applySoundCloudTrackMetadataFn
			originalOpen := openURLInBrowserFn
			originalDetect := detectBrowserDownloadedFileFn
			originalDownloads := browserDownloadsDirFn
			t.Cleanup(func() {
				enumerateSoundCloudTracksFn = originalEnumerate
				fetchSoundCloudFreeDownloadMetadataFn = originalFetch
				applySoundCloudTrackMetadataFn = originalApply
				openURLInBrowserFn = originalOpen
				detectBrowserDownloadedFileFn = originalDetect
				browserDownloadsDirFn = originalDownloads
			})
			enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
				return []soundCloudRemoteTrack{{ID: "17", Title: "Track", URL: "https://soundcloud.com/sample/track"}}, nil
			}
			fetchSoundCloudFreeDownloadMetadataFn = func(context.Context, soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
				return soundCloudFreeDownloadMetadata{Title: "Track", PurchaseURL: "https://hypeddit.com/sample"}, nil
			}
			openURLInBrowserFn = func(context.Context, string) error { return nil }
			browserDownloadsDirFn = func() (string, error) { return filepath.Dir(download), nil }
			detectBrowserDownloadedFileFn = func(context.Context, string, map[string]mediaFileSnapshot, time.Duration, soundCloudFreeDownloadMetadata) (string, error) {
				return download, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			applySoundCloudTrackMetadataFn = func(_ context.Context, path string, _ soundCloudFreeDownloadMetadata) error {
				if !strings.HasPrefix(path, filepath.Join(stageTestCanonical(t, target), ".udl-stage-sample-")) {
					t.Fatalf("tagging outside staging: %s", path)
				}
				stageTestAbsent(t, final)
				switch mode {
				case "interrupt":
					stageTestWrite(t, path, "incomplete tag write")
					cancel()
					return ctx.Err()
				case "clash during tagging":
					// Another writer creates the final name after staging starts.
					stageTestWrite(t, final, "other writer's audio")
				}
				stageTestWrite(t, path, "tagged audio")
				return nil
			}
			source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, Enabled: true, TargetDir: target,
				URL: "https://soundcloud.com/sample", StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl-freedl"}}
			cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}, Sources: []config.Source{source}}
			events := &captureEventEmitter{}
			syncer := NewSyncer(map[string]Adapter{"scdl-freedl": fakeAdapter{}}, noOpRunner{}, events)
			result, err := syncer.Sync(ctx, cfg, SyncOptions{})
			assertNoDownloadStages(t, target)
			statePath := filepath.Join(stateDir, source.StateFile)
			archivePath := filepath.Join(stateDir, "sample.archive.txt")
			if mode == "interrupt" {
				if !errors.Is(err, ErrInterrupted) || !result.Interrupted {
					t.Fatalf("expected interrupt: %+v, %v", result, err)
				}
				stageTestAbsent(t, final)
				stageTestAbsent(t, statePath)
				stageTestAbsent(t, archivePath)
				if stageTestRead(t, download) != "browser audio" {
					t.Fatal("browser copy lost")
				}
				return
			}
			if result.Succeeded != 1 || err != nil {
				t.Fatalf("expected success: %+v, %v", result, err)
			}
			if mode == "clash during tagging" {
				if stageTestRead(t, final) != "other writer's audio" || !stageTestEvent(events.events, output.LevelWarn, stageTestCanonical(t, final)) {
					t.Fatal("clash overwrote the competing file or went unreported")
				}
				final = filepath.Join(target, "track (1).wav")
				want := []SoundCloudRenamedDownload{{OriginalName: "track.wav", PublishedName: "track (1).wav", SourceID: "sample", TrackID: "17"}}
				if !slices.Equal(result.RenamedOnClash, want) {
					t.Fatalf("unexpected clash summary: %+v", result.RenamedOnClash)
				}
				var sourceFinished bool
				var printed bytes.Buffer
				for _, event := range events.events {
					switch event.Event {
					case output.EventSourceFinished:
						entries, _ := event.Details["renamed_on_clash"].([]SoundCloudRenamedDownload)
						sourceFinished = event.Level == output.LevelWarn && event.Details["renamed_on_clash_count"] == 1 && slices.Equal(entries, want)
					case output.EventSyncFinished:
						if err := output.NewHumanEmitter(&printed, &printed, true, false).Emit(event); err != nil {
							t.Fatal(err)
						}
					}
				}
				if !sourceFinished {
					t.Fatal("source-finished warning with structured clash details missing")
				}
				if !strings.Contains(printed.String(), "[sample] saved as 'track (1).wav' because 'track.wav' already exists\n") {
					t.Fatalf("clash missing from printed summary: %s", &printed)
				}
				t.Log("\n" + strings.TrimSpace(printed.String()))
			}
			if stageTestRead(t, final) != "tagged audio" {
				t.Fatal("tagged file was not published")
			}
			if got := stageTestRead(t, statePath); got != "soundcloud 17 "+filepath.Base(final)+"\n" {
				t.Fatalf("unexpected sync state %q", got)
			}
			if got := stageTestRead(t, archivePath); got != "soundcloud 17\n" {
				t.Fatalf("unexpected archive %q", got)
			}
			stageTestAbsent(t, download)
		})
	}
}

func TestStagedSourceLockAllowsOtherSources(t *testing.T) {
	for _, tc := range []struct {
		kind       string
		appendOnly bool
	}{
		{kind: "scdl"},
		{kind: "scdl", appendOnly: true},
		{kind: "deemix"},
		{kind: "scdl-freedl"},
	} {
		name := tc.kind
		if tc.appendOnly {
			name += "-append-only"
		}
		t.Run(name, func(t *testing.T) {
			target, stateDir := syncerTestDirs(t, t.TempDir(), "lock")
			source := config.Source{ID: "busy", Type: config.SourceTypeSoundCloud, Enabled: true, TargetDir: target,
				URL: "https://soundcloud.com/sample", StateFile: "busy.state", Sync: config.SyncPolicy{AppendOnly: tc.appendOnly},
				Adapter: config.AdapterSpec{Kind: tc.kind}}
			if tc.kind == "deemix" {
				source.Type = config.SourceTypeSpotify
			}
			other := source
			other.ID, other.StateFile = "available", "available.state"
			other.Type, other.Sync.AppendOnly = config.SourceTypeSoundCloud, false
			other.Adapter.Kind = "fake"
			lockPath := filepath.Join(stageTestCanonical(t, stateDir), source.StateFile) + ".lock"
			lock, busy, err := trySourceLock(lockPath)
			if err != nil || busy {
				t.Fatalf("acquire first lock: %v", err)
			}
			defer lock.release()

			original := enumerateSoundCloudTracksFn
			t.Cleanup(func() { enumerateSoundCloudTracksFn = original })
			enumerateSoundCloudTracksFn = func(_ context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
				if source.ID != other.ID {
					t.Fatalf("preflight ran for locked source %s", source.ID)
				}
				return nil, nil
			}
			events := &captureEventEmitter{}
			cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir, ContinueOnError: true}, Sources: []config.Source{source, other}}
			syncer := NewSyncer(map[string]Adapter{tc.kind: fakeAdapter{}, "fake": fakeAdapter{}}, noOpRunner{}, events)
			result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
			want := "source busy is already syncing in another udl process (lock " + lockPath + ")"
			if result.Failed != 1 || result.Succeeded != 1 || err != nil || !stageTestEvent(events.events, output.LevelError, want) {
				t.Fatalf("lock did not isolate source: %+v, %v, %+v", result, err, events.events)
			}
		})
	}
}

func TestSpotifyStageLockSurvivesFirstStateWrite(t *testing.T) {
	defaults := config.Defaults{StateDir: t.TempDir()}
	source := config.Source{Type: config.SourceTypeSpotify, StateFile: "songs.sync.spotify", Adapter: config.AdapterSpec{Kind: "deemix"}}
	state := filepath.Join(defaults.StateDir, source.StateFile)
	if err := os.Symlink("missing.spotify", state); err != nil {
		t.Fatal(err)
	}
	lockPath := func() string {
		path, err := resolveStageStatePath(source, defaults)
		if err != nil {
			t.Fatal(err)
		}
		return path + ".lock"
	}
	first, busy, err := trySourceLock(lockPath())
	if err != nil || busy {
		t.Fatalf("first lock: %v, busy %t", err, busy)
	}
	defer first.release()
	if err := upsertSpotifySyncStateEntry(state, "0000000001", "Song", "Song.mp3"); err != nil {
		t.Fatal(err)
	}
	second, busy, err := trySourceLock(lockPath())
	if !busy && err != nil {
		t.Fatal(err)
	}
	if !busy {
		second.release()
		t.Fatal("second sync bypassed the active lock after the first Spotify state write")
	}
}

func TestSCDLStageLockFollowsMissingRecordTarget(t *testing.T) {
	defaults := config.Defaults{StateDir: t.TempDir()}
	source := config.Source{Type: config.SourceTypeSoundCloud, StateFile: "songs.sync.scdl",
		Adapter: config.AdapterSpec{Kind: "scdl"}, Sync: config.SyncPolicy{AppendOnly: true}}
	target := filepath.Join(defaults.StateDir, "missing.scdl")
	if err := os.Symlink(target, filepath.Join(defaults.StateDir, source.StateFile)); err != nil {
		t.Fatal(err)
	}
	path, err := resolveStageStatePath(source, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(stageTestCanonical(t, defaults.StateDir), "missing.scdl") {
		t.Fatal("scdl would not lock the receiver's missing state target")
	}
}

func TestStateFileAliasRespectsActiveStageLock(t *testing.T) {
	target, stateDir := syncerTestDirs(t, t.TempDir(), "alias")
	state := filepath.Join(stateDir, "sample.scdl")
	stageTestWrite(t, state, "")
	if err := os.Symlink(state, filepath.Join(stateDir, "alias.scdl")); err != nil {
		t.Fatal(err)
	}
	lock, busy, err := trySourceLock(state + ".lock")
	if err != nil || busy {
		t.Fatalf("lock state: %v, busy %t", err, busy)
	}
	defer lock.release()
	active := filepath.Join(target, ".udl-stage-sample-123", "active.part")
	stageTestWrite(t, active, "downloading")
	source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, Enabled: true, TargetDir: target,
		URL: "https://soundcloud.com/sample", StateFile: "alias.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
	cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}, Sources: []config.Source{source}}
	original := enumerateSoundCloudTracksFn
	t.Cleanup(func() { enumerateSoundCloudTracksFn = original })
	enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) { return nil, nil }
	events := &captureEventEmitter{}
	syncer := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}}, noOpRunner{}, events)
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if result.Failed != 1 || err != nil || !stageTestEvent(events.events, output.LevelError, "already syncing") {
		t.Errorf("alias bypassed lock: failed=%d err=%v", result.Failed, err)
	}
	if got := stageTestRead(t, active); got != "downloading" {
		t.Errorf("active stage changed: %q", got)
	}
}

func TestSCDLMediaPublicationFailureFailsSource(t *testing.T) {
	target, stateDir := syncerTestDirs(t, t.TempDir(), "publish")
	source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, TargetDir: target,
		URL: "https://soundcloud.com/sample", StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
	cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}}
	// A regular file blocks creation of the destination directory even when run as root.
	blocked := filepath.Join(target, "album")
	stageTestWrite(t, blocked, "existing")
	runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
		dir, state, archive := spec.Args[2], spec.Args[3], spec.Args[4]
		first, second := filepath.Join(dir, "good.m4a"), filepath.Join(dir, "album", "blocked.m4a")
		stageTestWrite(t, first, "good")
		stageTestWrite(t, second, "blocked")
		stageTestWrite(t, state, fmt.Sprintf("soundcloud 20 %s\nsoundcloud 21 %s\n", first, second))
		stageTestWrite(t, archive, "soundcloud 20\nsoundcloud 21\n")
		stageTestWrite(t, filepath.Join(dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n%q\t%q\n", "20", first, "21", second))
		return ExecResult{}
	})
	events := &captureEventEmitter{}
	syncer := NewSyncer(nil, runner, events)
	outcome := syncer.runSoundCloudSCDL(context.Background(), cfg, source, stagedSCDLTestAdapter{}, source, nil, nil,
		soundCloudStateSwap{}, DownloadOrderNewestFirst, SyncOptions{})
	if outcome.Failed != 1 || outcome.Succeeded != 0 || !stageTestEvent(events.events, output.LevelError, "album") {
		t.Errorf("publication failure: failed=%d succeeded=%d", outcome.Failed, outcome.Succeeded)
	}
	if got := stageTestRead(t, blocked); got != "existing" {
		t.Errorf("existing file changed: %q", got)
	}
	final := filepath.Join(stageTestCanonical(t, target), "good.m4a")
	if got := stageTestRead(t, final); got != "good" {
		t.Errorf("published track: %q", got)
	}
	if got := stageTestRead(t, filepath.Join(stateDir, source.StateFile)); got != "soundcloud 20 "+final+"\n" {
		t.Errorf("state: %q", got)
	}
	if got := stageTestRead(t, filepath.Join(stateDir, "sample.archive.txt")); got != "soundcloud 20\n" {
		t.Errorf("archive: %q", got)
	}
}

func TestRecoverStagesBeforeZeroDownloadPlan(t *testing.T) {
	target, stateDir := syncerTestDirs(t, t.TempDir(), "recovery")
	leftover := filepath.Join(target, ".udl-stage-sample-123")
	legacy := filepath.Join(target, ".udl-append-456")
	other := filepath.Join(target, ".udl-stage-sample-other-789")
	for _, dir := range []string{leftover, legacy, other} {
		stageTestWrite(t, filepath.Join(dir, "partial.flac"), "partial")
	}
	source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, Enabled: true, TargetDir: target,
		URL: "https://soundcloud.com/sample", StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
	cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}, Sources: []config.Source{source}}
	original := enumerateSoundCloudTracksFn
	t.Cleanup(func() { enumerateSoundCloudTracksFn = original })
	enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
		stageTestAbsent(t, leftover)
		return nil, nil
	}
	events := &captureEventEmitter{}
	runner := stageTestRunner(func(context.Context, ExecSpec) ExecResult {
		t.Fatal("started downloader for zero downloads")
		return ExecResult{}
	})
	syncer := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}}, runner, events)
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if result.Succeeded != 1 || err != nil {
		t.Fatalf("zero-download sync failed: %+v, %v", result, err)
	}
	if !stageTestEvent(events.events, output.LevelWarn, filepath.Join(stageTestCanonical(t, target), filepath.Base(leftover))+" containing 1 file(s)") ||
		!stageTestEvent(events.events, output.LevelWarn, filepath.Join(stageTestCanonical(t, target), filepath.Base(legacy))+" contains 1 file(s)") {
		t.Fatalf("missing stage recovery warnings: %+v", events.events)
	}
	for _, dir := range []string{legacy, other} {
		if stageTestRead(t, filepath.Join(dir, "partial.flac")) != "partial" {
			t.Fatalf("modified another staging directory: %s", dir)
		}
	}
}

func TestLibraryScansSkipStages(t *testing.T) {
	target := t.TempDir()
	stage := filepath.Join(target, "album", ".udl-stage-sample-123")
	for _, rel := range []string{"track.flac", "track.jpg", "track.part"} {
		stageTestWrite(t, filepath.Join(stage, rel), "staged")
	}
	stageTestWrite(t, filepath.Join(target, "album", "published.mp3"), "published")
	if got := scanLocalMediaTitleIndex(target); len(got) != 1 || got["published"] != 1 {
		t.Fatalf("SoundCloud index: %v", got)
	}
	if got := scanLocalMediaTitlePathIndex(target); len(got) != 1 || len(got["published"]) != 1 {
		t.Fatalf("Spotify index: %v", got)
	}
	if got, err := snapshotMediaFiles(target); err != nil || len(got) != 1 {
		t.Fatalf("media snapshot: %v, %v", got, err)
	}
	if got, err := snapshotArtifacts(target, []string{".jpg", ".part"}); err != nil || len(got) != 0 {
		t.Fatalf("artifact snapshot: %v, %v", got, err)
	}
	if got, err := snapshotBrowserInProgressFiles(target); err != nil || len(got) != 0 {
		t.Fatalf("browser snapshot: %v, %v", got, err)
	}
}

func TestDownloadStageKeepsFinishedNamesAndWarnsAboutSkippedFiles(t *testing.T) {
	target, stateDir := syncerTestDirs(t, t.TempDir(), "filenames")
	source := config.Source{ID: "sample", TargetDir: target, StateFile: "sample.scdl"}
	stage, err := openSCDLDownloadStage(source, config.Defaults{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	events := &captureEventEmitter{}
	syncer := NewSyncer(nil, noOpRunner{}, events)
	finished := []string{"song.temp.mp3", ".udl-cover.mp3", "song.tmp", "song.lock", "song.download", "album.part-fragment/song.mp3"}
	skipped := []string{"song.mp3.part", "song.mp3.ytdl", "song.mp3.part-Frag12", "song.mp3.crdownload", ".udl-private/hidden.mp3", ".udl-private/" + SCDLCompletedFile}
	var completed, wantState, archive, wantArchive strings.Builder
	for i, name := range append(append([]string{}, finished...), skipped...) {
		id := i + 1
		path := filepath.Join(stage.dir, filepath.FromSlash(name))
		stageTestWrite(t, path, "audio")
		fmt.Fprintf(&completed, "%q\t%q\n", fmt.Sprint(id), path)
		fmt.Fprintf(&archive, "soundcloud %d\n", id)
		if i < len(finished) {
			fmt.Fprintf(&wantState, "soundcloud %d %s\n", id, filepath.Join(stage.target, filepath.FromSlash(name)))
			fmt.Fprintf(&wantArchive, "soundcloud %d\n", id)
		}
	}
	external := filepath.Join(t.TempDir(), "outside.mp3")
	stageTestWrite(t, external, "outside audio")
	fmt.Fprintf(&completed, "%q\t%q\n", "99", external)
	stageTestWrite(t, filepath.Join(stage.dir, scdlPrivateState), "soundcloud 99 "+external+"\n")
	stageTestWrite(t, filepath.Join(stage.dir, scdlPrivateArchive), archive.String()+"soundcloud 99\n")
	stageTestWrite(t, filepath.Join(stage.dir, SCDLCompletedFile), completed.String())
	if err := stage.saveArchiveBaseline(); err != nil {
		t.Fatal(err)
	}
	if err := stage.finish(syncer, source.ID, &sourceRunOutcome{}); !errors.Is(err, errSCDLCompletedOutsideStage) || !strings.Contains(err.Error(), external) || stage.retain {
		t.Fatalf("finish stage: %v", err)
	}
	syncer.cleanupDownloadStage(source.ID, stage.downloadStage, scdlStageControls...)
	for _, name := range finished {
		if _, err := os.Stat(filepath.Join(target, filepath.FromSlash(name))); err != nil {
			t.Error(err)
		}
	}
	for _, name := range append(skipped, SCDLCompletedFile, scdlArchiveBaselineFile) {
		stageTestAbsent(t, filepath.Join(target, filepath.FromSlash(name)))
		path := filepath.Join(stage.dir, filepath.FromSlash(name))
		wantWarning := name != SCDLCompletedFile && name != scdlArchiveBaselineFile
		if got := stageTestEvent(events.events, output.LevelWarn, fmt.Sprintf("discarding staged file %q", path)); got != wantWarning {
			t.Errorf("discard warning for %s = %t, want %t", name, got, wantWarning)
		}
	}
	if got := stageTestRead(t, stage.statePath); got != wantState.String() {
		t.Errorf("unexpected sync state %q", got)
	}
	if got := stageTestRead(t, stage.archivePath); got != wantArchive.String() {
		t.Errorf("unexpected archive %q", got)
	}
}

func TestDownloadStageRejectsSymlinksAndUnsafeComponents(t *testing.T) {
	target := t.TempDir()
	stage, err := openDownloadStage(target, "sample")
	if err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	stageTestWrite(t, filepath.Join(external, "track.flac"), "external")
	if err := os.Symlink(external, filepath.Join(stage.dir, "nested")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"real/track.flac", ".udl-private/track.flac", "track\t.flac"} {
		stageTestWrite(t, filepath.Join(stage.dir, filepath.FromSlash(name)), "audio")
	}
	for _, rel := range []string{"nested/track.flac", "nested/../track.flac", "../track.flac", "real//track.flac", ".udl-private/track.flac", "track\t.flac"} {
		if _, err := stage.publish(filepath.FromSlash(rel), "track.flac"); err == nil {
			t.Errorf("published unsafe path %s", rel)
		}
	}
	stageTestWrite(t, filepath.Join(stage.dir, "real.flac"), "audio")
	if err := os.Symlink(external, filepath.Join(target, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.publish("real.flac", filepath.Join("alias", "new.flac")); err == nil {
		t.Fatal("published outside target via symlink")
	}
	stageTestAbsent(t, filepath.Join(external, "new.flac"))
	stageTestAbsent(t, filepath.Join(target, "track.flac"))

	info, err := os.Stat(filepath.Join(stage.dir, "real.flac"))
	if err != nil {
		t.Fatal(err)
	}
	published, err := stage.publish("real.flac", filepath.Join("artist", "album", "real.flac"))
	if err != nil {
		t.Fatal(err)
	}
	publishedInfo, err := os.Stat(published)
	if err != nil || !os.SameFile(info, publishedInfo) {
		t.Fatalf("publish did not link the staged file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stage.dir, "real.flac")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stage retained the private link: %v", err)
	}
}

func TestDownloadSourceLockSurvivesParentCloseWhileSubprocessRuns(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "sample.state.lock")
	lock, busy, err := trySourceLock(lockPath)
	if err != nil || busy {
		t.Fatalf("acquire source lock: %v", err)
	}
	if lock.inherited == nil {
		lock.release()
		t.Skip("platform has no inheritable flock")
	}
	defer lock.release()
	cmd := exec.Command("/bin/sh", "-c", "read -r line")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	InheritSourceLock(context.WithValue(context.Background(), sourceLockContextKey{}, lock.inherited), cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lock.release()
	second, busy, acquireErr := trySourceLock(lockPath)
	if _, err := fmt.Fprintln(stdin, "exit"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if !busy || acquireErr == nil {
		if second.release != nil {
			second.release()
		}
		t.Fatal("source lock released while subprocess was running")
	}
	last, busy, err := trySourceLock(lockPath)
	if err != nil || busy {
		t.Fatalf("lock remained held after subprocess exit: %v", err)
	}
	last.release()
}

func TestRecoverOrdinarySCDLStageDiscardsPendingRecords(t *testing.T) {
	target, stateDir := syncerTestDirs(t, t.TempDir(), "recovery")
	source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, Enabled: true, TargetDir: target,
		URL: "https://soundcloud.com/sample", StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
	defaults := config.Defaults{StateDir: stateDir}
	statePath := filepath.Join(stateDir, source.StateFile)
	archivePath := filepath.Join(stateDir, "sample.archive.txt")
	existing := filepath.Join(target, "present.m4a")
	stageTestWrite(t, existing, "existing audio")
	beforeState := "soundcloud 10 " + existing + "\n"
	beforeArchive := "soundcloud 10\n"
	stageTestWrite(t, statePath, beforeState)
	stageTestWrite(t, archivePath, beforeArchive)

	stage, err := openSCDLDownloadStage(source, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if err := stage.saveArchiveBaseline(); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(stage.dir, "pending.m4a")
	stageTestWrite(t, pending, "staged audio")
	stageTestWrite(t, filepath.Join(stage.dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", "20", pending))
	stageTestWrite(t, statePath, beforeState+"soundcloud 20 "+pending+"\n")
	stageTestWrite(t, archivePath, beforeArchive+"soundcloud 20\nsoundcloud 30\n")

	syncer := NewSyncer(nil, noOpRunner{}, nil)
	if err := syncer.recoverDownloadStages(defaults, source, true); err != nil {
		t.Fatal(err)
	}
	assertNoDownloadStages(t, target)
	if got := stageTestRead(t, statePath); got != beforeState {
		t.Fatalf("unexpected recovered state %q", got)
	}
	if got := stageTestRead(t, archivePath); got != beforeArchive+"soundcloud 30\n" {
		t.Fatalf("unexpected recovered archive %q", got)
	}
	stageTestAbsent(t, filepath.Join(target, "pending.m4a"))
}

type stagedSCDLTestAdapter struct{ fakeAdapter }

func (a stagedSCDLTestAdapter) BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (ExecSpec, error) {
	spec, err := a.fakeAdapter.BuildExecSpec(source, defaults, timeout)
	spec.Args = append(spec.Args, source.StateFile, source.DownloadArchivePath)
	return spec, err
}

func TestSuccessfulSCDLStageCleanupDoesNotWarnAboutControlFiles(t *testing.T) {
	for _, mode := range []struct {
		name       string
		appendOnly bool
	}{
		{name: "ordinary"},
		{name: "append-only", appendOnly: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			target, stateDir := syncerTestDirs(t, t.TempDir(), "cleanup")
			source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, TargetDir: target,
				URL: "https://soundcloud.com/sample", StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"},
				Sync: config.SyncPolicy{AppendOnly: mode.appendOnly}}
			cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}}
			track := soundCloudRemoteTrack{ID: "20", URL: "https://soundcloud.com/sample/track"}
			adapter := stagedSCDLTestAdapter{}
			runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
				state, archive := spec.Args[len(spec.Args)-2], spec.Args[len(spec.Args)-1]
				dir := spec.Dir
				if !mode.appendOnly {
					dir = spec.Args[2]
				}
				audio := filepath.Join(dir, "track.m4a")
				stageTestWrite(t, audio, "audio")
				stageTestWrite(t, state, "soundcloud 20 "+audio+"\n")
				stageTestWrite(t, archive, "soundcloud 20\n")
				if !mode.appendOnly {
					stageTestWrite(t, filepath.Join(dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", track.ID, audio))
				}
				return ExecResult{}
			})
			events := &captureEventEmitter{}
			syncer := NewSyncer(nil, runner, events)
			ctx := context.Background()
			var outcome sourceRunOutcome
			if mode.appendOnly {
				outcome = syncer.runSoundCloudAppendOnly(ctx, cfg, source, adapter, source,
					&SoundCloudPreflight{PlannedDownloadCount: 1}, []soundCloudRemoteTrack{track}, DownloadOrderNewestFirst, SyncOptions{})
			} else {
				outcome = syncer.runSoundCloudSCDL(ctx, cfg, source, adapter, source, nil, nil,
					soundCloudStateSwap{}, DownloadOrderNewestFirst, SyncOptions{})
			}
			if outcome.Succeeded != 1 {
				t.Fatalf("download failed: %+v, events: %+v", outcome, events.events)
			}
			if got := stageTestRead(t, filepath.Join(target, "track.m4a")); got != "audio" {
				t.Errorf("published audio = %q", got)
			}
			if stageTestEvent(events.events, output.LevelWarn, "discarding staged file") {
				t.Errorf("unexpected discard warning: %+v", events.events)
			}
			assertNoDownloadStages(t, target)
		})
	}
}

func TestPlannedSCDLGapRepairCommitsPublishedPath(t *testing.T) {
	target, stateDir := syncerTestDirs(t, t.TempDir(), "plan")
	source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, Enabled: true, TargetDir: target,
		URL: "https://soundcloud.com/sample", StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
	cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}, Sources: []config.Source{source}}
	state := filepath.Join(stateDir, source.StateFile)
	archive := filepath.Join(stateDir, "sample.archive.txt")
	stageTestWrite(t, state, "soundcloud 10 existing.m4a\nsoundcloud 20 missing.m4a\n")
	stageTestWrite(t, filepath.Join(target, "existing.m4a"), "existing audio")
	stageTestWrite(t, archive, "soundcloud 10\nsoundcloud 20\n")
	origEnumerate := enumerateSoundCloudTracksWithLimitFn
	t.Cleanup(func() { enumerateSoundCloudTracksWithLimitFn = origEnumerate })
	enumerateSoundCloudTracksWithLimitFn = func(context.Context, config.Source, int) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{{ID: "20", Title: "Missing"}}, nil
	}
	runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
		privateState, privateArchive := spec.Args[3], spec.Args[4]
		if privateState == state || privateArchive == archive || strings.Contains(stageTestRead(t, privateArchive), "soundcloud 20") {
			t.Fatalf("gap repair used unfiltered state or archive: %+v", spec)
		}
		dir := spec.Args[2]
		audio := filepath.Join(dir, "replacement.m4a")
		stageTestWrite(t, audio, "repaired audio")
		stageTestWrite(t, privateState, "soundcloud 20 "+audio+"\n")
		stageTestWrite(t, privateArchive, "soundcloud 20\n")
		stageTestWrite(t, filepath.Join(dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", "20", audio))
		for _, observer := range spec.StdoutObservers {
			observer("[download] Destination: " + audio)
			observer("[download] 100% of 2.00MiB in 00:02")
		}
		return ExecResult{}
	})
	syncer := NewSyncer(map[string]Adapter{"scdl": stagedSCDLTestAdapter{}}, runner, nil)
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{
		Plan: true, PlanLimit: 10,
		SelectPlanRows: func(sourceID string, rows []PlanRow) (PlanSelectionResult, error) {
			return PlanSelectionResult{
				Manifest: testExecutionManifest(t, sourceID, rows, []int{1}, DownloadOrderNewestFirst),
			}, nil
		},
	})
	if err != nil || result.Succeeded != 1 {
		t.Fatalf("gap repair failed: %+v, %v", result, err)
	}
	final := filepath.Join(stageTestCanonical(t, target), "replacement.m4a")
	if got := stageTestRead(t, state); got != "soundcloud 10 existing.m4a\nsoundcloud 20 "+final+"\n" {
		t.Fatalf("unexpected merged state %q", got)
	}
	if got := stageTestRead(t, archive); got != "soundcloud 10\nsoundcloud 20\n" {
		t.Fatalf("unexpected merged archive %q", got)
	}
	if stageTestRead(t, final) != "repaired audio" || stageTestRead(t, filepath.Join(target, "existing.m4a")) != "existing audio" {
		t.Fatal("gap repair did not preserve the existing media and publish the replacement")
	}
	assertNoDownloadStages(t, target)
}

func TestSCDLCompletionOutsideStageFailsSourceAndKeepsPublishedTrack(t *testing.T) {
	for _, pathKind := range []string{"absolute", "symlink"} {
		t.Run(pathKind, func(t *testing.T) {
			target, stateDir := syncerTestDirs(t, t.TempDir(), "escape")
			source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, TargetDir: target,
				URL: "https://soundcloud.com/sample", StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
			cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}}
			escape := filepath.Join(t.TempDir(), "escape.m4a")
			var reportedPath string
			runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
				dir, state, archive := spec.Args[2], spec.Args[3], spec.Args[4]
				audio := filepath.Join(dir, "track.m4a")
				stageTestWrite(t, audio, "staged audio")
				stageTestWrite(t, escape, "outside audio")
				reportedPath = escape
				if pathKind == "symlink" {
					reportedPath = filepath.Join(dir, filepath.Base(escape))
					if err := os.Symlink(escape, reportedPath); err != nil {
						t.Fatal(err)
					}
				}
				stageTestWrite(t, state, fmt.Sprintf("soundcloud 20 %s\nsoundcloud 21 %s\n", reportedPath, audio))
				stageTestWrite(t, archive, "soundcloud 20\nsoundcloud 21\n")
				stageTestWrite(t, filepath.Join(dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n%q\t%q\n", "20", reportedPath, "21", audio))
				return ExecResult{}
			})
			events := &captureEventEmitter{}
			syncer := NewSyncer(nil, runner, events)
			outcome := syncer.runSoundCloudSCDL(context.Background(), cfg, source, stagedSCDLTestAdapter{}, source, nil, nil,
				soundCloudStateSwap{}, DownloadOrderNewestFirst, SyncOptions{})
			if outcome.Failed != 1 || outcome.Succeeded != 0 {
				t.Fatalf("expected source failure, got %+v", outcome)
			}
			if !slices.ContainsFunc(events.events, func(event output.Event) bool {
				return event.Event == output.EventSourceFailed && event.Level == output.LevelError &&
					event.SourceID == source.ID && strings.Contains(event.Message, reportedPath)
			}) {
				t.Fatalf("expected source error naming %q in %+v", reportedPath, events.events)
			}
			if got := stageTestRead(t, escape); got != "outside audio" {
				t.Errorf("stray file = %q", got)
			}
			resolvedTarget, err := resolveDownloadTarget(target)
			if err != nil {
				t.Fatal(err)
			}
			final := filepath.Join(resolvedTarget, "track.m4a")
			if got := stageTestRead(t, final); got != "staged audio" {
				t.Errorf("published file = %q", got)
			}
			if got := stageTestRead(t, filepath.Join(stateDir, source.StateFile)); got != "soundcloud 21 "+final+"\n" {
				t.Errorf("sync state = %q", got)
			}
			if got := stageTestRead(t, filepath.Join(stateDir, "sample.archive.txt")); got != "soundcloud 21\n" {
				t.Errorf("archive = %q", got)
			}
			assertNoDownloadStages(t, target)
		})
	}
}

func TestPlannedSCDLUsesCompletionRecordsWithoutProgress(t *testing.T) {
	for _, name := range []string{"completed", "escaped"} {
		t.Run(name, func(t *testing.T) {
			target, stateDir := syncerTestDirs(t, t.TempDir(), "quiet")
			source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, TargetDir: target,
				URL: "https://soundcloud.com/sample", StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
			cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}}
			escape := filepath.Join(t.TempDir(), "escape.m4a")
			stageTestWrite(t, filepath.Join(stateDir, source.StateFile), "")
			runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
				dir, state, archive := spec.Args[2], spec.Args[3], spec.Args[4]
				audio := filepath.Join(dir, "track.m4a")
				stageTestWrite(t, audio, "staged audio")
				stateRows := "soundcloud 21 " + audio + "\n"
				archiveRows := "soundcloud 21\n"
				completions := fmt.Sprintf("%q\t%q\n", "21", audio)
				if name == "escaped" {
					stageTestWrite(t, escape, "outside audio")
					stateRows += "soundcloud 20 " + escape + "\n"
					archiveRows += "soundcloud 20\n"
					completions += fmt.Sprintf("%q\t%q\n", "20", escape)
				}
				stageTestWrite(t, state, stateRows)
				stageTestWrite(t, archive, archiveRows)
				stageTestWrite(t, filepath.Join(dir, SCDLCompletedFile), completions)
				return ExecResult{}
			})
			events := &captureEventEmitter{}
			syncer := NewSyncer(nil, runner, events)
			outcome := syncer.runSoundCloudSCDL(context.Background(), cfg, source, stagedSCDLTestAdapter{}, source,
				&SoundCloudPreflight{PlannedDownloadCount: 1}, nil, soundCloudStateSwap{}, DownloadOrderNewestFirst, SyncOptions{Plan: true})
			if name == "escaped" {
				if outcome.Failed != 1 || outcome.Succeeded != 0 ||
					!stageTestEvent(events.events, output.LevelError, "completed scdl path is outside the stage") {
					t.Errorf("expected an escaped-path failure, got %+v, events: %+v", outcome, events.events)
				}
			} else if outcome.Succeeded != 1 || outcome.Failed != 0 {
				t.Errorf("expected success, got %+v, events: %+v", outcome, events.events)
			}
			final := filepath.Join(stageTestCanonical(t, target), "track.m4a")
			if got := stageTestRead(t, final); got != "staged audio" {
				t.Errorf("published file = %q", got)
			}
			if got := stageTestRead(t, filepath.Join(stateDir, source.StateFile)); got != "soundcloud 21 "+final+"\n" {
				t.Errorf("sync state = %q", got)
			}
			if got := stageTestRead(t, filepath.Join(stateDir, "sample.archive.txt")); got != "soundcloud 21\n" {
				t.Errorf("archive = %q", got)
			}
			assertNoDownloadStages(t, target)
		})
	}
}

func TestRecoverOrdinarySCDLPartialPublication(t *testing.T) {
	for _, failure := range []string{"state", "archive", "changed destination"} {
		t.Run(failure, func(t *testing.T) {
			target, stateDir := syncerTestDirs(t, t.TempDir(), "publication")
			source := config.Source{ID: "sample", TargetDir: target, StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
			defaults := config.Defaults{StateDir: stateDir}
			stage, err := openSCDLDownloadStage(source, defaults)
			if err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(target, "track.mp3")
			stageTestWrite(t, original, "other track")
			staged := filepath.Join(stage.dir, "track.mp3")
			stageTestWrite(t, staged, "new track")
			stageTestWrite(t, filepath.Join(stage.dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", "20", staged))
			blocked := stage.archivePath
			if failure == "state" {
				blocked = stage.statePath
			}
			if err := os.Mkdir(blocked, 0o700); err != nil {
				t.Fatal(err)
			}
			syncer := NewSyncer(nil, noOpRunner{}, nil)
			if err := stage.finish(syncer, source.ID, &sourceRunOutcome{}); err == nil || !stage.retain {
				t.Fatalf("publication succeeded despite blocked %s or did not retain its stage: %v", failure, err)
			}
			published := filepath.Join(stage.target, "track (1).mp3")
			if stageTestRead(t, published) != "new track" || stageTestRead(t, staged) != "new track" || stageTestRead(t, original) != "other track" {
				t.Fatal("publication failed to retain the staged identity or changed the existing track")
			}
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			if failure == "changed destination" {
				if err := os.Remove(published); err != nil {
					t.Fatal(err)
				}
				stageTestWrite(t, published, "external replacement")
				err := syncer.recoverDownloadStages(defaults, source, true)
				if err == nil || !strings.Contains(err.Error(), "destination changed") || stageTestRead(t, published) != "external replacement" {
					t.Fatalf("recovery touched the replaced file or missed the change: %v", err)
				}
				stageTestAbsent(t, filepath.Join(stage.target, "track (2).mp3"))
				return
			}
			// A gap in the numbering must not cause another publication on retry.
			if err := os.Remove(original); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := syncer.recoverDownloadStages(defaults, source, true); err != nil {
					t.Fatal(err)
				}
			}
			assertNoDownloadStages(t, target)
			stageTestAbsent(t, original)
			stageTestAbsent(t, filepath.Join(stage.target, "track (2).mp3"))
			if stageTestRead(t, published) != "new track" ||
				stageTestRead(t, stage.statePath) != "soundcloud 20 "+published+"\n" ||
				stageTestRead(t, stage.archivePath) != "soundcloud 20\n" {
				t.Fatal("retry did not commit exactly one file, state row and archive record")
			}
		})
	}
}

func TestRecoverPartiallyCleanedSCDLStage(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy marker: %t", legacy), func(t *testing.T) {
			target, stateDir := syncerTestDirs(t, t.TempDir(), "cleanup")
			source := config.Source{ID: "sample", TargetDir: target, StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
			defaults := config.Defaults{StateDir: stateDir}
			stage, err := openSCDLDownloadStage(source, defaults)
			if err != nil {
				t.Fatal(err)
			}
			staged := filepath.Join(stage.dir, "track.mp3")
			stageTestWrite(t, staged, "new track")
			stageTestWrite(t, filepath.Join(stage.dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", "20", staged))
			syncer := NewSyncer(nil, noOpRunner{}, nil)
			if err := stage.finish(syncer, source.ID, &sourceRunOutcome{}); err != nil {
				t.Fatal(err)
			}
			stageTestAbsent(t, staged)
			journal := filepath.Join(stage.dir, scdlPublicationsDir)
			if legacy {
				if err := os.Rename(filepath.Join(stage.dir, scdlStageCleanup), filepath.Join(journal, scdlPublicationComplete)); err != nil {
					t.Fatal(err)
				}
				if resumed, err := syncer.resumeSCDLPublications(stage.downloadStage, source, defaults); err != nil || !resumed {
					t.Fatalf("legacy completion was not recognized: %v, %v", resumed, err)
				}
			}
			// Leave the journal directory and completion report but remove a
			// journal entry and the baseline, as an interrupted cleanup can.
			for _, path := range []string{filepath.Join(journal, "20"), filepath.Join(stage.dir, scdlArchiveBaselineFile)} {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			other := filepath.Join(stage.target, ".udl-stage-sample-other-123", "other.mp3")
			stageTestWrite(t, other, "another source")
			for range 2 {
				if err := syncer.recoverDownloadStages(defaults, source, true); err != nil {
					t.Fatal(err)
				}
			}
			stageTestAbsent(t, stage.dir)
			published := filepath.Join(stage.target, "track.mp3")
			stageTestAbsent(t, filepath.Join(stage.target, "track (1).mp3"))
			if stageTestRead(t, other) != "another source" || stageTestRead(t, published) != "new track" ||
				stageTestRead(t, stage.statePath) != "soundcloud 20 "+published+"\n" ||
				stageTestRead(t, stage.archivePath) != "soundcloud 20\n" {
				t.Fatal("cleanup changed committed records or another source")
			}
		})
	}
}
