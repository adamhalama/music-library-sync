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

func TestMatchIndex(t *testing.T) {
	snapshot := Snapshot{Tracks: []Track{
		{Index: 42, Path: "/Music/one.mp3", Artist: "Ártist", Title: "One"},
		{Path: "/Music/duplicate.mp3", Title: "Solo"},
		{Path: " /Music/sub/../duplicate.mp3 ", Title: "Other"},
		{Path: "/Music/two.mp3", Artist: "Two", Title: "Three"},
		{Artist: "Three", Title: "Two"},
		{Artist: "Echo", Title: "Echo"},
		{Title: "!!"},
	}}
	index := NewMatchIndex(snapshot)
	snapshot.Tracks[0] = Track{} // A later edit must not change the index.
	for _, tc := range []struct {
		path, title string
		want        Match
	}{
		{" /Music/./one.mp3 ", "Solo", Match{MatchPath, 0}},
		{"/Music/duplicate.mp3", "Other", Match{MatchAmbiguous, -1}},
		{"/Music/two.mp3", "Two Three", Match{MatchPath, 3}},
		{"/missing", "ÁRTIST - One", Match{MatchMetadata, 0}},
		{"", "One / Ártist", Match{MatchMetadata, 0}},
		{"", "One", Match{MatchNone, -1}},
		{"", "Solo", Match{MatchMetadata, 1}},
		{"", "Echo Echo", Match{MatchMetadata, 5}},
		{"", "Three Two", Match{MatchAmbiguous, -1}},
		{"", "!!", Match{MatchNone, -1}},
		{" ", "", Match{MatchNone, -1}},
	} {
		if got := index.MatchTrack(tc.path, tc.title); got != tc.want {
			t.Errorf("match (%q, %q) = %+v, want %+v", tc.path, tc.title, got, tc.want)
		}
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
		index := NewMatchIndex(snapshot)
		for pass := 0; pass < 2; pass++ {
			for j, track := range snapshot.Tracks[:100] {
				path := ""
				if pass == 1 {
					path = track.Path
				}
				if got := index.MatchTrack(path, "Artist - "+track.Title); got.Index != j {
					b.Fatalf("track %d: unexpected match %+v", j, got)
				}
			}
		}
	}
}
