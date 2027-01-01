package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

func BenchmarkSpotifyWaveMigration(b *testing.B) {
	var tracks []spotifyMigrationTrack
	var files []spotifyMigrationLocal
	for i := 0; i < 1000; i++ {
		title := fmt.Sprintf("Song %d", i)
		tracks = append(tracks, spotifyMigrationTrack{spotifyRemoteTrack: spotifyRemoteTrack{ID: fmt.Sprintf("%022d", i), Title: title, Artist: "Björk", Duration: time.Minute}})
		files = append(files, spotifyMigrationLocal{Path: title + ".mp3", spotifyMigrationTags: spotifyMigrationTags{Title: title, Artist: "Björk", Duration: time.Minute}})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(matchSpotifyMigration(tracks, files)) != len(tracks) {
			b.Fatal("missing matches")
		}
	}
}

func BenchmarkSpotifyWaveBackfill(b *testing.B) {
	path := filepath.Join(b.TempDir(), "state")
	var entries []spotifyStateBackfillEntry
	for i := 0; i < 500; i++ {
		entries = append(entries, spotifyStateBackfillEntry{ID: fmt.Sprintf("%022d", i), DisplayName: "Artist - Song", LocalPath: fmt.Sprintf("%d.mp3", i)})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := os.WriteFile(path, []byte("# existing\n"), 0600); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if n, err := appendSpotifyStateBackfillEntries(path, entries, &spotifySyncState{}); err != nil || n != len(entries) {
			b.Fatal(n, err)
		}
	}
}

func spotifyWaveFiles(b *testing.B, dir string) ([]spotifyRemoteTrack, map[string]string) {
	var tracks []spotifyRemoteTrack
	paths := map[string]string{}
	for i := 0; i < 500; i++ {
		id := fmt.Sprintf("%022d", i)
		tracks = append(tracks, spotifyRemoteTrack{ID: id, Title: id})
		paths[id] = id + ".mp3"
		if err := os.WriteFile(filepath.Join(dir, paths[id]), []byte("x"), 0600); err != nil {
			b.Fatal(err)
		}
	}
	return tracks, paths
}

func BenchmarkSpotifyWavePlan(b *testing.B) {
	cfg, source, dir, path := testSpotifyDeemixPlanSource(b)
	tracks, paths := spotifyWaveFiles(b, dir)
	var state strings.Builder
	for _, t := range tracks {
		fmt.Fprintln(&state, formatSpotifyStateLine(t.ID, spotifyStateEntry{DisplayName: "Artist - Song", LocalPath: paths[t.ID]}))
	}
	if err := os.WriteFile(path, []byte(state.String()), 0600); err != nil {
		b.Fatal(err)
	}
	withSpotifyDeemixPlanStubs(b, tracks)
	calls := 0
	page := strings.Repeat(" ", 8192) + `<meta property="og:title" content="Song" /><meta property="og:description" content="Artist · Album · Song · 2025" />`
	fetchSpotifyTrackMetadataFn = func(context.Context, string) (spotifyTrackMetadata, error) {
		calls++
		return parseSpotifyTrackMetadataFromHTML(page)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan, err := NewSpotifyDeemixPlanProvider().Build(context.Background(), cfg, source, SyncOptions{Plan: true})
		if err != nil || len(plan.Rows()) != len(tracks) {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(calls)/float64(b.N), "lookups/op")
}

func BenchmarkSpotifyWaveScratch(b *testing.B) {
	root := b.TempDir()
	dir := filepath.Join(root, "source")
	if err := os.Mkdir(dir, 0700); err != nil {
		b.Fatal(err)
	}
	tracks, paths := spotifyWaveFiles(b, dir)
	record := verifiedPlaylist{SourceID: "source"}
	for _, t := range tracks {
		record.Order = append(record.Order, t.ID)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req, err := NewPublicationRequest(config.Source{ID: record.SourceID}, "", nil, io.Discard)
		if err != nil {
			b.Fatal(err)
		}
		req.PhoneKnown = map[string]bool{}
		if _, err := req.observeSpotify(context.Background(), nil, root, record, paths, nil); err != nil {
			b.Fatal(err)
		}
	}
}
