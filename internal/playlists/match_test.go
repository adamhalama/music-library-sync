package playlists

import (
	"fmt"
	"testing"
)

func TestMatchTrackPrefersExactPath(t *testing.T) {
	snapshot := Snapshot{Tracks: []Track{
		{Artist: "One", Title: "Same", Path: "/Music/one.m4a"},
		{Artist: "Two", Title: "Same", Path: "/Music/two.m4a"},
	}}
	got := MatchTrack(snapshot, "/Music/two.m4a", "anything")
	if got.Status != MatchPath || got.Index != 1 {
		t.Fatalf("unexpected match: %#v", got)
	}
}

func TestMatchTrackUsesConservativeMetadata(t *testing.T) {
	snapshot := Snapshot{Tracks: []Track{{Artist: "Artist", Title: "Track"}}}
	got := MatchTrack(snapshot, "", "Artist - Track")
	if got.Status != MatchMetadata || got.Index != 0 {
		t.Fatalf("unexpected match: %#v", got)
	}
}

func TestMatchTrackRejectsAmbiguousMetadata(t *testing.T) {
	snapshot := Snapshot{Tracks: []Track{{Title: "Track"}, {Title: "Track"}}}
	got := MatchTrack(snapshot, "", "Track")
	if got.Status != MatchAmbiguous {
		t.Fatalf("unexpected match: %#v", got)
	}
}

// Each operation covers a full plan with two eligibility passes.
func BenchmarkPlaylistEligibility(b *testing.B) {
	var snapshot Snapshot
	for i := 0; i < 500; i++ {
		snapshot.Tracks = append(snapshot.Tracks, Track{
			Artist: "Artist", Title: fmt.Sprintf("Track %d", i), Path: fmt.Sprintf("/Music/%d.mp3", i),
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for pass := 0; pass < 2; pass++ {
			for j, track := range snapshot.Tracks[:100] {
				path := ""
				if pass == 1 {
					path = track.Path
				}
				if got := MatchTrack(snapshot, path, "Artist - "+track.Title); got.Index != j {
					b.Fatalf("track %d: unexpected match %+v", j, got)
				}
			}
		}
	}
}
