package engine

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/output"
)

func findTrackEvent(events []output.Event, kind output.EventName, trackID string) (output.Event, bool) {
	for _, event := range events {
		if event.Event == kind && event.Details["track_id"] == trackID {
			return event, true
		}
	}
	return output.Event{}, false
}

func hasTrackDone(events []output.Event, trackID string) bool {
	if _, ok := findTrackEvent(events, output.EventTrackDone, trackID); ok {
		return true
	}
	return slices.ContainsFunc(events, func(event output.Event) bool {
		return strings.Contains(event.Message, "[done] "+trackID)
	})
}

func TestSpotifyDeemixGapRetry(t *testing.T) {
	const (
		known   = "1111111111"
		missing = "2222222222"
		blocked = "Your account can't stream the track from your current country and no alternative found"
	)
	for _, tc := range []struct {
		name, reason string
		result       ExecResult
		unavailable  bool
	}{
		{"reported complete without output", "no-media", ExecResult{StdoutTail: "[Artist - Track] Download complete"}, false},
		{"country restriction", "country-restricted", ExecResult{StderrTail: blocked}, false},
		{"blocked alternative", "publication-failed", ExecResult{StdoutTail: blocked}, false},
		{"command failure", "exit-1", ExecResult{ExitCode: 1}, false},
		{"catalog miss", "unavailable-on-deezer", ExecResult{StderrTail: "GWAPIError: Track unavailable on Deezer"}, true},
		{"no ISRC match", "unavailable-on-deezer", ExecResult{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, target, statePath := testSpotifyDeemixPlanSource(t)
			cfg.Sources[0].DeemixRuntimeDir = t.TempDir()
			withSpotifyDeemixPlanStubs(t, []spotifyRemoteTrack{
				{ID: known, Title: "Existing", Position: 1},
				{ID: missing, Title: "Track", Artist: "Artist", Position: 2},
			})
			const previous = known + "\tpath=Existing.flac\n"
			stageTestWrite(t, statePath, previous)
			stageTestWrite(t, filepath.Join(target, "Existing.flac"), "original")
			original := lookupDeezerTrackForSpotifyFn
			t.Cleanup(func() { lookupDeezerTrackForSpotifyFn = original })
			noMatch := tc.name == "no ISRC match"
			if noMatch {
				lookupDeezerTrackForSpotifyFn = func(context.Context, *spotifyDeezerLookup, string) (string, bool, error) {
					return "", false, nil
				}
			}

			run := func(retry bool) (SyncResult, []output.Event) {
				t.Helper()
				var urls []string
				runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
					urls = append(urls, spec.Args[0])
					if retry {
						// A warning with a successful alternative still counts.
						stageTestWrite(t, filepath.Join(spec.Args[2], "Track.flac"), "download")
						return ExecResult{StdoutTail: "Your account can't stream the track from your current country"}
					}
					if tc.reason == "publication-failed" {
						stageTestWrite(t, filepath.Join(spec.Args[2], "Existing.flac", "Track.flac"), "alternative")
					}
					if tc.result.ExitCode != 0 {
						stageTestWrite(t, filepath.Join(spec.Args[2], "Track.flac"), "incomplete")
					}
					return tc.result
				})
				events := &captureEventEmitter{}
				syncer := NewSyncer(map[string]Adapter{"deemix": fakeDeemixAdapter{}}, runner, events)
				result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
				want := []string{spotifyTrackURL(missing)}
				if noMatch && !retry {
					want = nil
				}
				if err != nil || !slices.Equal(urls, want) {
					t.Fatalf("sync requests %v, want %v: %v", urls, want, err)
				}
				assertNoDownloadStages(t, target)
				if stageTestRead(t, filepath.Join(target, "Existing.flac")) != "original" {
					t.Fatal("existing file changed")
				}
				return result, events.events
			}
			result, events := run(false)
			if hasTrackDone(events, missing) || stageTestRead(t, statePath) != previous {
				t.Fatal("unsuccessful track marked done or state changed")
			}
			stageTestAbsent(t, filepath.Join(target, "Track.flac"))
			kind := output.EventTrackFail
			if tc.unavailable {
				kind = output.EventTrackSkip
				if result.Succeeded != 1 {
					t.Fatalf("unavailable track failed source: %+v", result)
				}
			} else if result.Failed != 1 || !slices.ContainsFunc(events, func(e output.Event) bool {
				return e.Event == output.EventSourceFailed && e.Details["track_id"] == missing &&
					e.Details["reason"] == tc.reason && strings.Contains(e.Message, tc.reason) && strings.Contains(e.Message, "Artist - Track")
			}) {
				t.Fatalf("missing source failure for %s: %+v", tc.reason, events)
			}
			if event, ok := findTrackEvent(events, kind, missing); !ok || event.Details["reason"] != tc.reason {
				t.Fatalf("missing %s: %+v", kind, event)
			}

			lookupDeezerTrackForSpotifyFn = original
			result, events = run(true)
			state, err := parseSpotifySyncState(statePath)
			if err != nil || result.Succeeded != 1 || !hasTrackDone(events, missing) ||
				state.Entries[missing].LocalPath != "Track.flac" || state.Entries[known].LocalPath != "Existing.flac" ||
				stageTestRead(t, filepath.Join(target, "Track.flac")) != "download" {
				t.Fatalf("retry failed: %+v, %+v, %v", result, state, err)
			}
		})
	}
}

func TestSpotifyDeemixLocalMatchingSkipsPresentAndDownloadsGaps(t *testing.T) {
	const (
		trackUpperExt   = "8111111111"
		trackMultiArt   = "8222222222"
		trackSidecars   = "8333333333"
		trackZeroBytes  = "8444444444"
		trackDeletedGap = "8555555555"
	)
	tracks := []spotifyRemoteTrack{
		{ID: trackUpperExt, Title: "Track One", Artist: "Artist One", Position: 1},
		{ID: trackMultiArt, Title: "Collab Song", Artist: "Lead Artist, Guest Artist", Position: 2},
		{ID: trackSidecars, Title: "Only Sidecars", Artist: "Artist Three", Position: 3},
		{ID: trackZeroBytes, Title: "Zero Byte", Artist: "Artist Four", Position: 4},
		{ID: trackDeletedGap, Title: "Deleted Track", Artist: "Artist Five", Position: 5},
	}
	cfg, _, target, statePath := testSpotifyDeemixPlanSource(t)
	cfg.Sources[0].DeemixRuntimeDir = t.TempDir()
	withSpotifyDeemixPlanStubs(t, tracks)

	// Present media files eligible for local matching and backfill.
	stageTestWrite(t, filepath.Join(target, "Nested", "Artist One - Track One.FLAC"), "upper-ext-audio")
	stageTestWrite(t, filepath.Join(target, "Lead Artist - Collab Song.mp3"), "collab-audio")

	// Non-media, partial, staged, and empty files must not satisfy local matching.
	stageTestWrite(t, filepath.Join(target, "Artist Three - Only Sidecars.flac.part"), "partial")
	stageTestWrite(t, filepath.Join(target, "Artist Three - Only Sidecars.jpg"), "cover")
	stagedFixtureDir := filepath.Join(target, ".udl-stage-spotify-deemix-fixture")
	stageTestWrite(t, filepath.Join(stagedFixtureDir, "Artist Three - Only Sidecars.flac"), "staged")
	stageTestWrite(t, filepath.Join(target, "Artist Four - Zero Byte.mp3"), "")

	// Known state entry whose recorded local file is missing on disk.
	if err := upsertSpotifySyncStateEntry(statePath, trackDeletedGap, "Artist Five - Deleted Track", "Deleted.flac"); err != nil {
		t.Fatalf("seed known gap state: %v", err)
	}

	var executedURLs []string
	runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
		executedURLs = append(executedURLs, spec.Args[0])
		name := filepath.Base(spec.Args[0]) + ".flac"
		stageTestWrite(t, filepath.Join(spec.Args[2], name), "downloaded-"+name)
		return ExecResult{ExitCode: 0}
	})

	syncer := NewSyncer(map[string]Adapter{"deemix": fakeDeemixAdapter{}}, runner, nil)
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected local matching sync to succeed, got %+v", result)
	}

	wantURLs := []string{
		spotifyTrackURL(trackSidecars),
		spotifyTrackURL(trackZeroBytes),
		spotifyTrackURL(trackDeletedGap),
	}
	if !reflect.DeepEqual(executedURLs, wantURLs) {
		t.Fatalf("unexpected planned downloads after local matching: got=%v want=%v", executedURLs, wantURLs)
	}

	// Only the pre-created staged fixture directory should remain; no run stages should leak.
	stages, err := filepath.Glob(filepath.Join(target, ".udl-stage-*"))
	if err != nil || !reflect.DeepEqual(stages, []string{stagedFixtureDir}) {
		t.Fatalf("unexpected stage directories after sync: got=%v err=%v", stages, err)
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	wantPaths := map[string]string{
		trackUpperExt:   "Nested/Artist One - Track One.FLAC",
		trackMultiArt:   "Lead Artist - Collab Song.mp3",
		trackSidecars:   trackSidecars + ".flac",
		trackZeroBytes:  trackZeroBytes + ".flac",
		trackDeletedGap: trackDeletedGap + ".flac",
	}
	for id, wantPath := range wantPaths {
		if got := state.Entries[id].LocalPath; got != wantPath {
			t.Fatalf("state local path for %s = %q, want %q", id, got, wantPath)
		}
	}
	if got := stageTestRead(t, filepath.Join(target, "Nested", "Artist One - Track One.FLAC")); got != "upper-ext-audio" {
		t.Fatalf("upper-ext file modified: %q", got)
	}
	if got := stageTestRead(t, filepath.Join(target, "Lead Artist - Collab Song.mp3")); got != "collab-audio" {
		t.Fatalf("collab file modified: %q", got)
	}
}
