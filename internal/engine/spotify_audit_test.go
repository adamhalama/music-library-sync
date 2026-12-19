package engine

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	id3 "github.com/bogem/id3v2/v2"
	"github.com/jaa/update-downloads/internal/config"
)

func spotifyAuditFixture(t *testing.T, state string, files map[string]string) config.Source {
	t.Helper()
	root := t.TempDir()
	source := config.Source{
		Type: config.SourceTypeSpotify, Adapter: config.AdapterSpec{Kind: "deemix"},
		StateFile: filepath.Join(root, "songs.sync.spotify"), TargetDir: filepath.Join(root, "music"),
	}
	if err := os.Mkdir(source.TargetDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source.StateFile, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(source.TargetDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return source
}

func checkSpotifyAudit(t *testing.T, source config.Source, want ...string) []SpotifyAuditEntry {
	t.Helper()
	got, err := AuditSpotifyState(source)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %v", got, want)
	}
	for i, entry := range got {
		if entry.TrackID != fmt.Sprintf("%010d", i+1) || entry.Status != want[i] || entry.Reason == "" {
			t.Errorf("entry %d: got %+v, want %s", i+1, entry, want[i])
		}
	}
	return got
}

func TestAuditSpotifyStateReadOnly(t *testing.T) {
	source := spotifyAuditFixture(t, `# udl spotify state v2
0000000004	title=Sunset
0000000001
0000000002	title=Artist+-+Song	path=Album%2F01+Song.FLAC
0000000003	title=Another+-+Track	path=Old%2FTrack.mp3
0000000005	path=Deleted.mp3
0000000006	title=Artist+-+New
0000000007	path=Old%2FMoved.mp3
0000000008	title=Artist+-+Moved	path=Wrong.mp3
`, map[string]string{
		"Album/01 Song.FLAC": "audio", "New/Track.mp3": "audio", "Sunset (Remix).mp3": "audio",
		"Artist - New.mp3": "audio", "Sub/Moved.m4a": "audio", "Artist - Moved.mp3": "audio",
		".udl-stage-songs-123/Deleted.mp3": "staged", ".udl-append-123/Deleted.flac": "staged",
		"Deleted.mp3.part": "partial", "Deleted.mp3": "", "Deleted.jpg": "image",
	})
	// Capture names, bytes and metadata for both state and library, including
	// staged files. A scan must also leave directory contents unchanged.
	snapshot := func() map[string]string {
		files := map[string]string{}
		err := filepath.WalkDir(filepath.Dir(source.StateFile), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			var data []byte
			if !d.IsDir() {
				data, err = os.ReadFile(path)
			}
			files[path] = fmt.Sprintf("%s %s %s", info.Mode(), info.ModTime(), data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := snapshot()
	rows := checkSpotifyAudit(t, source, "unknown", "present", "moved", "missing", "missing", "present", "moved", "moved")
	if rows[1].DisplayName != "Artist - Song" || rows[3].Reason != "no matching filename" {
		t.Errorf("unexpected state metadata: %+v", rows)
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("scan changed files: before %v, after %v", before, after)
	}
}

func TestAuditSpotifyStateConflictingEvidence(t *testing.T) {
	source := spotifyAuditFixture(t, `0000000001	path=Shared.mp3
0000000002	path=Shared.mp3
0000000003	path=Exact.mp3
0000000004	title=Exact
0000000005	path=First%2FSimilar.flac
0000000006	title=Similar
0000000007	title=Multiple
0000000008	title=Another	path=Old%2FDifferent.mp3
`, map[string]string{
		"Shared.mp3": "audio", "Exact.mp3": "audio", "Similar.mp3": "audio",
		"Multiple.flac": "audio", "Sub/Multiple.mp3": "audio", "Another.mp3": "audio", "Different.mp3": "audio",
	})
	checkSpotifyAudit(t, source, "ambiguous", "ambiguous", "present", "ambiguous", "ambiguous", "ambiguous", "ambiguous", "ambiguous")
}

func TestAuditSpotifyStateUnsafeAndIncompleteFiles(t *testing.T) {
	source := spotifyAuditFixture(t, `0000000001	path=..%2FOutside.mp3
0000000002	path=%2FInside.mp3
0000000003	path=link.mp3
0000000004	path=alias%2FOutside.mp3
0000000005	path=.udl-stage-1%2FInside.mp3
0000000006	path=Partial.part.mp3
0000000007	path=Empty.mp3
0000000008	path=Cover.jpg
0000000009	path=dir%2F..%2FInside.mp3
`, map[string]string{
		"Inside.mp3": "audio", "Partial.part.mp3": "partial", "Empty.mp3": "", "Cover.jpg": "photo", "Cover.mp3": "audio",
		".udl-stage-1/Inside.mp3": "audio",
	})
	parent := filepath.Dir(source.TargetDir)
	outside := filepath.Join(parent, "Outside.mp3")
	if err := os.WriteFile(outside, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"link.mp3": outside, "alias": parent} {
		if err := os.Symlink(target, filepath.Join(source.TargetDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	checkSpotifyAudit(t, source, "unknown", "unknown", "unknown", "unknown", "unknown", "missing", "missing", "missing", "unknown")
}

func TestAuditSpotifyStateLegacyAndSibling(t *testing.T) {
	source := spotifyAuditFixture(t, "0000000001\tpath=Album%2FSong.mp3\n", map[string]string{"Album/Song.mp3": "audio"})
	source.StateFile = filepath.Join(filepath.Dir(source.StateFile), "songs.sync.spotdl")
	checkSpotifyAudit(t, source, "present")
	legacy := `{"songs":[{"song_id":"0000000001","artist":"Artist","name":"Song"}]}` + "\n0000000002\n"
	if err := os.WriteFile(source.StateFile, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	rows := checkSpotifyAudit(t, source, "present", "unknown")
	if rows[0].DisplayName != "Artist - Song" {
		t.Errorf("missing legacy metadata: %+v", rows)
	}
	source.Adapter.Kind = "spotdl"
	checkSpotifyAudit(t, source, "missing", "unknown")
}

func TestAuditSpotifyStatePathSpelling(t *testing.T) {
	source := spotifyAuditFixture(t, "0000000001\tpath=Artist%2FSong.mp3\n", map[string]string{"artist/song.mp3": "audio"})
	if _, err := os.Stat(filepath.Join(source.TargetDir, "Artist", "Song.mp3")); os.IsNotExist(err) {
		checkSpotifyAudit(t, source, "moved")
	} else {
		checkSpotifyAudit(t, source, "present")
	}
}

func TestAuditSpotifyStateUnavailableInputs(t *testing.T) {
	source := spotifyAuditFixture(t, "", nil)
	checkSpotifyAudit(t, source)
	missing := filepath.Join(t.TempDir(), "missing")
	for _, input := range []config.Source{
		{StateFile: missing, TargetDir: source.TargetDir},
		{StateFile: source.StateFile, TargetDir: missing},
		{StateFile: source.StateFile, TargetDir: source.StateFile},
	} {
		if _, err := AuditSpotifyState(input); err == nil {
			t.Errorf("expected error for source %+v", input)
		}
	}
}

func TestAuditSpotifyStateInvalidRecords(t *testing.T) {
	for _, raw := range []string{
		`{"songs": [`,
		`{"songs": [{"song_id": "invalid"}]}`,
		`{"unexpected":[]}`,
		"0000000001\nnot a state record\n",
	} {
		source := spotifyAuditFixture(t, raw, nil)
		if rows, err := AuditSpotifyState(source); err == nil || rows != nil {
			t.Errorf("expected incomplete state to fail, got %+v, %v", rows, err)
		}
	}
}

func TestAuditSpotifyStateEmbeddedIDs(t *testing.T) {
	const id = "1234567890123456789012"
	var tag bytes.Buffer
	audio := id3.NewEmptyTag()
	audio.AddFrame("WOAS", id3.UnknownFrame{Body: []byte(spotifyTrackURL(id))})
	if _, err := audio.WriteTo(&tag); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, state, status string
	}{
		{"id only", id, "present"},
		{"moved", id + "\tpath=Old.mp3", "moved"},
		{"conflicting path", "0000000001\tpath=New.mp3", "ambiguous"},
		{"conflicting title", "0000000001\ttitle=New", "ambiguous"},
		{"duplicate tags", id, "ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"New.mp3": tag.String()}
			if tc.name == "duplicate tags" {
				files["Copy.mp3"] = tag.String()
			}
			rows, err := AuditSpotifyState(spotifyAuditFixture(t, tc.state, files))
			if err != nil || len(rows) != 1 || rows[0].Status != tc.status {
				t.Fatalf("expected %s, got %+v, %v", tc.status, rows, err)
			}
		})
	}
}
