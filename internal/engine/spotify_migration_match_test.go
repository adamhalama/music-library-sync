package engine

import (
	"testing"
	"time"
)

func TestMatchSpotifyMigrationPrefersIDISRCTags(t *testing.T) {
	tracks := []spotifyMigrationTrack{
		{spotifyRemoteTrack: spotifyRemoteTrack{ID: "AAAAAAAAAAAAAAAAAAAAAA", Title: "Same Name"}, ISRC: "USABC1234567"},
		{spotifyRemoteTrack: spotifyRemoteTrack{ID: "BBBBBBBBBBBBBBBBBBBBBB", Title: "Same Name"}, ISRC: "USDEF1234567"},
		{spotifyRemoteTrack: spotifyRemoteTrack{ID: "CCCCCCCCCCCCCCCCCCCCCC", Title: "Night (feat. Guest) - DJ Remix", Artist: "Björk, Guest", Duration: 100 * time.Second}},
	}
	files := []spotifyMigrationLocal{
		{Path: "id.mp3", ID: tracks[0].ID, spotifyMigrationTags: spotifyMigrationTags{ISRC: tracks[1].ISRC}},
		{Path: "isrc.mp3", spotifyMigrationTags: spotifyMigrationTags{ISRC: tracks[1].ISRC}},
		{Path: "tag.mp3", spotifyMigrationTags: spotifyMigrationTags{Title: "Night feat. Guest - DJ Remix", Artist: "Björk/Guest", Duration: 103 * time.Second}},
	}
	got := matchSpotifyMigration(tracks, files)
	for i, method := range []string{"ID", "ISRC", "tags"} {
		if got[tracks[i].ID] != (spotifyMigrationMatch{Local: i, Method: method}) {
			t.Fatalf("want %s for %s, got %+v", method, tracks[i].ID, got)
		}
	}
}

func TestMatchSpotifyMigrationRejectsWeakOrAmbiguousCandidates(t *testing.T) {
	track := spotifyMigrationTrack{
		spotifyRemoteTrack: spotifyRemoteTrack{ID: "AAAAAAAAAAAAAAAAAAAAAA", Title: "Song - DJ Remix", Artist: "Artist", Duration: 100 * time.Second},
		ISRC:               "USABC1234567",
	}
	good := spotifyMigrationTags{Title: "Song (DJ Remix)", Artist: "Artist", Duration: 100 * time.Second}
	tests := map[string][]spotifyMigrationTags{
		"duration outside tolerance": {{Title: good.Title, Artist: good.Artist, Duration: 103*time.Second + time.Millisecond}},
		"missing duration":           {{Title: good.Title, Artist: good.Artist}},
		"other version":              {{Title: "Song - Other DJ Remix", Artist: good.Artist, Duration: good.Duration}},
		"other artist":               {{Title: good.Title, Artist: "Other", Duration: good.Duration}},
		"conflicting ISRC":           {{Title: good.Title, Artist: good.Artist, Duration: good.Duration, ISRC: "USDEF1234567"}},
		"ambiguous tags":             {good, good},
	}
	for name, tags := range tests {
		t.Run(name, func(t *testing.T) {
			var files []spotifyMigrationLocal
			for _, tag := range tags {
				files = append(files, spotifyMigrationLocal{Path: "song.mp3", spotifyMigrationTags: tag})
			}
			if got := matchSpotifyMigration([]spotifyMigrationTrack{track}, files); len(got) > 0 {
				t.Fatalf("unexpected match: %+v", got)
			}
		})
	}
}

func TestMergeLegacyMigrationState(t *testing.T) {
	const trackID = "AAAAAAAAAAAAAAAAAAAAAA"
	remote := []spotifyRemoteTrack{{ID: trackID, Title: trackID}}
	payload := []byte(`{"songs":[{"song_id":"` + trackID + `","name":"Song","artists":["Artist"],"isrc":"us-abc-12-34567","duration":195}]}` + "\n" +
		trackID + "\tpath=nested%2Fsong.mp3\n")
	tracks, err := mergeLegacyMigrationState(remote, payload)
	if err != nil {
		t.Fatal(err)
	}
	got := tracks[0]
	if got.Title != "Song" || got.Artist != "Artist" || got.Duration != 195*time.Second ||
		got.ISRC != "USABC1234567" || got.Path != "nested/song.mp3" {
		t.Fatalf("unexpected legacy metadata: %+v", got)
	}
}
