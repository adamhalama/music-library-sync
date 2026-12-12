package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
	"github.com/jaa/update-downloads/internal/songchange"
)

func TestSoundCloudLookupsIgnoreConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	script := `#!/bin/sh
case " $* " in
 *' --ignore-config '*' --flat-playlist '*) printf '123\tTitle\thttps://soundcloud.com/example/song\n';;
 *) echo 'lookup used downloader config or missed flat mode' >&2; exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "yt-dlp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := config.Source{URL: "https://soundcloud.com/example/likes", Adapter: config.AdapterSpec{Kind: "scdl"}}
	tracks, err := enumerateSoundCloudTracks(context.Background(), source)
	if err != nil || len(tracks) != 1 || tracks[0].ID != "123" {
		t.Fatalf("lookup = %v, %v", tracks, err)
	}
	tracks, err = StreamSoundCloudTracks(context.Background(), source, 10, nil)
	if err != nil || len(tracks) != 1 || tracks[0].ID != "123" {
		t.Fatalf("streaming lookup = %v, %v", tracks, err)
	}
}

func TestSoundCloudVerificationRowsPreserveTrackURL(t *testing.T) {
	rows := []byte(`{"id":"123","title":"Track\twith a tab\nand a newline","webpage_url":"https://soundcloud.com/example/song","ie_key":"Soundcloud"}`)
	tracks, complete := parseSoundCloudVerificationRows(rows)
	if !complete || len(tracks) != 1 || tracks[0].Title != "Track\twith a tab\nand a newline" || tracks[0].URL != "https://soundcloud.com/example/song" {
		t.Fatalf("verification rows = %+v, complete = %v", tracks, complete)
	}
}

func TestFailureCleanupOnlyRemovesTemporaryArtifacts(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"song.mp3", "song.mp3.part", "song.opus", "song.flac", "song.aiff"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	suffixes := artifactSuffixesForAdapter("scdl")
	for _, suffix := range suffixes {
		if isMediaExt(strings.ToLower(suffix)) {
			t.Fatalf("audio extension %s can trigger cleanup", suffix)
		}
	}
	removed, err := cleanupNewArtifacts(dir, nil, suffixes)
	if err != nil || len(removed) != 1 || filepath.Base(removed[0]) != "song.mp3.part" {
		t.Fatalf("cleanup removed %v, error %v", removed, err)
	}
}

func TestSpotDLKeepsAnUnmatchedDepartureForTheNextRun(t *testing.T) {
	root := t.TempDir()
	playlist := serveSpotDLPlaylist(t, `{"length":1,"contents":{"items":[{"uri":"spotify:track:currentTrack"}]}}`)
	old := spotDLSnapshot{Query: []string{playlist}, Songs: []json.RawMessage{json.RawMessage(`{"song_id":"departedTrack","name":"Missing Song","artist":"Example"}`)}}
	current := spotDLSnapshot{Query: []string{playlist}, Songs: []json.RawMessage{json.RawMessage(`{"song_id":"currentTrack"}`)}}
	syncer := NewSyncer(nil, nil, nil)
	outcome := sourceRunOutcome{}
	opts := SyncOptions{ConfirmSongChanges: func(string, bool) (bool, error) {
		t.Fatal("an unmatched track must never be offered for deletion")
		return false, nil
	}}
	syncer.retainSpotDLSongs(context.Background(), config.Source{ID: "spotdl", URL: playlist}, root, old, &current, spotifySyncState{}, opts, &outcome)
	if len(outcome.KeptSongs) != 1 || !strings.Contains(outcome.KeptSongs[0].Reason, "not found") ||
		len(current.Songs) != 2 || !bytes.Equal(current.Songs[1], old.Songs[0]) {
		t.Fatalf("unmatched song missing from result or retained state: %+v, %+v", outcome, current)
	}
}

func TestSoundCloudRemovalDoesNotOfferTracksAddedDuringDownload(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "new.mp3")
	statePath := filepath.Join(root, "state.scdl")
	if err := os.WriteFile(path, []byte("new audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte("soundcloud 202 new.mp3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(nil, nil, nil)
	swap := soundCloudStateSwap{OriginalSyncPath: statePath, RemoteTracks: []soundCloudRemoteTrack{{ID: "101"}}}
	opts := SyncOptions{ConfirmSongChanges: func(string, bool) (bool, error) {
		t.Fatal("a track added after preflight must never be offered for deletion")
		return false, nil
	}}
	if err := syncer.removeDepartedSoundCloud(context.Background(), config.Source{TargetDir: root}, swap, opts, &sourceRunOutcome{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func serveSpotDLPlaylist(t *testing.T, contents string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/embed/"):
			fmt.Fprint(w, `<script id="__NEXT_DATA__">{"props":{"pageProps":{"state":{"settings":{"session":{"accessToken":"fixture"}}}}}}</script>`)
		case strings.HasPrefix(r.URL.Path, "/contents/") && r.Header.Get("Authorization") == "Bearer fixture" && r.URL.Query().Get("from") == "0":
			fmt.Fprint(w, contents)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	embed, base := spotifyEmbedPlaylistBaseURL, spotifyPlaylistContentsBaseURL
	spotifyEmbedPlaylistBaseURL, spotifyPlaylistContentsBaseURL = server.URL+"/embed/", server.URL+"/contents/"
	t.Cleanup(func() { spotifyEmbedPlaylistBaseURL, spotifyPlaylistContentsBaseURL = embed, base })
	return "https://open.spotify.com/playlist/playlistTest"
}

func TestSpotDLVerifiesDeparturesAgainstCompletePlaylist(t *testing.T) {
	for _, tc := range []struct {
		name, contents string
		wantKept       bool
	}{
		{"omitted by spotDL", `{"length":1,"contents":{"items":[{"uri":"spotify:track:previousTrack"}]}}`, false},
		{"missing page", `{"length":2,"contents":{"items":[{"uri":"spotify:track:currentTrack"}]}}`, true},
		{"missing total", `{"contents":{}}`, true},
		{"missing contents", `{"length":0}`, true},
		{"missing items array", `{"length":0,"contents":{}}`, true},
		{"endpoint unavailable", `unavailable`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			playlist := serveSpotDLPlaylist(t, tc.contents)
			root := t.TempDir()
			audio := filepath.Join(root, "Example - Previous.mp3")
			if err := os.WriteFile(audio, []byte("original audio"), 0o600); err != nil {
				t.Fatal(err)
			}
			previous := json.RawMessage(`{"song_id":"previousTrack","name":"Previous","artist":"Example"}`)
			old := spotDLSnapshot{Query: []string{playlist}, Songs: []json.RawMessage{previous}}
			current := spotDLSnapshot{Query: []string{playlist}, Songs: []json.RawMessage{json.RawMessage(`{"song_id":"currentTrack"}`)}}
			opts := SyncOptions{ConfirmSongChanges: func(string, bool) (bool, error) {
				t.Fatal("a track may still belong to the playlist")
				return true, nil
			}}
			var outcome sourceRunOutcome
			NewSyncer(nil, nil, nil).retainSpotDLSongs(context.Background(), config.Source{ID: "example", URL: playlist}, root, old, &current, spotifySyncState{}, opts, &outcome)
			if len(current.Songs) != 2 || !bytes.Equal(current.Songs[1], previous) {
				t.Fatalf("prior snapshot entry was lost: %+v", current)
			}
			if audioBytes, err := os.ReadFile(audio); err != nil || string(audioBytes) != "original audio" {
				t.Fatalf("audio changed: %q, %v", audioBytes, err)
			}
			if tc.wantKept {
				if len(outcome.KeptSongs) != 1 || outcome.KeptSongs[0].Reason != "could not verify playlist, kept" {
					t.Fatalf("unverified departure missing from kept report: %+v", outcome)
				}
			} else if len(outcome.KeptSongs) != 0 {
				t.Fatalf("verified playlist member reported as a departure: %+v", outcome)
			}
		})
	}
}

func TestUnsupportedSoundCloudSignInRefusesBeforeEnumeration(t *testing.T) {
	const token = "fixture-auth-token"
	for _, tc := range []struct {
		name string
		args []string
		cfg  string
	}{
		{name: "abbreviated argument", args: []string{"--auth-tok=" + token}},
		{name: "continued config value", cfg: "[scdl]\nauth_token =\n  " + token},
		{name: "yt-dlp separate password", args: []string{"--yt-dlp-args", "--password " + token}},
		{name: "yt-dlp inline browser cookies", args: []string{"--yt-dlp-args=--cookies-from-browser=firefox:" + token}},
		{name: "yt-dlp attached short password", args: []string{"--yt-dlp-args", "-qp" + token}},
		{name: "yt-dlp netrc switch", args: []string{"--yt-dlp-args", "-n"}},
		{name: "yt-dlp authorization header", args: []string{"--yt-dlp-args", "--add-headers 'Authorization: OAuth " + token + "'"}},
		{name: "yt-dlp cookie header", args: []string{"--yt-dlp-args", "--add-header=\"cOoKiE: session=" + token + "\""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "music")
			state := filepath.Join(root, "state")
			configDir := filepath.Join(root, "config")
			for _, dir := range []string{target, state, filepath.Join(configDir, "scdl")} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("XDG_CONFIG_HOME", configDir)
			for path, content := range map[string]string{
				filepath.Join(configDir, "scdl", "scdl.cfg"): tc.cfg,
				filepath.Join(target, "private.mp3"):         "private audio",
				filepath.Join(state, "source.scdl"):          "soundcloud 900 private.mp3\n",
			} {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			source := config.Source{ID: "source", Enabled: true, Type: config.SourceTypeSoundCloud,
				TargetDir: target, URL: "https://soundcloud.com/example/likes", StateFile: "source.scdl",
				Adapter: config.AdapterSpec{Kind: "scdl", ExtraArgs: tc.args}}
			cfg := config.Config{Defaults: config.Defaults{StateDir: state}, Sources: []config.Source{source}}
			enumerate := enumerateSoundCloudTracksFn
			t.Cleanup(func() { enumerateSoundCloudTracksFn = enumerate })
			enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
				t.Fatal("unsupported credentials reached track enumeration")
				return nil, nil
			}
			emitter := &captureEventEmitter{}
			runner := &execResultRunner{}
			syncer := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}}, runner, emitter)
			result, err := syncer.Sync(context.Background(), cfg, SyncOptions{
				ConfirmSongChanges: func(string, bool) (bool, error) {
					t.Fatal("offered a removal based on anonymous membership")
					return false, nil
				},
			})
			if err != nil || result.Failed != 1 || len(runner.specs) != 0 {
				t.Fatalf("expected setup to fail before downloading, got %+v, %v, %d downloader calls", result, err, len(runner.specs))
			}
			foundWarning := false
			for _, event := range emitter.events {
				if strings.Contains(event.Message, token) {
					t.Fatal("an event exposed the token")
				}
				if event.Level == output.LevelError && strings.Contains(event.Message, "udl can't verify the signed-in track list") {
					foundWarning = true
				}
			}
			if !foundWarning {
				t.Fatalf("missing sign-in warning: %+v", emitter.events)
			}
		})
	}
}

func TestSongRemovalsKeepSharedAppendOnlyFile(t *testing.T) {
	root := t.TempDir()
	protected := filepath.Join(root, "append-only")
	if err := os.Mkdir(protected, 0o700); err != nil {
		t.Fatal(err)
	}
	song := filepath.Join(protected, "track.mp3")
	if err := os.WriteFile(song, []byte("protected audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(protected, alias); err != nil {
		t.Fatal(err)
	}
	path, info := localSong(root, filepath.Join(alias, "track.mp3"))
	var outcome sourceRunOutcome
	removed := NewSyncer(nil, nil, nil).applySongRemovals(context.Background(), config.Source{ID: "other"}, root,
		[]pendingRemoval{{item: songchange.Item{Path: path, Kind: songchange.Remove}, file: info}},
		SyncOptions{
			appendOnlyTargets: config.AppendOnlyTargets{protected},
			ConfirmSongChanges: func(string, bool) (bool, error) {
				t.Fatal("offered removal of an append-only song")
				return true, nil
			},
		}, &outcome)
	if len(removed) != 0 || len(outcome.KeptSongs) != 1 {
		t.Fatalf("removed=%v kept=%v", removed, outcome.KeptSongs)
	}
	if got, err := os.ReadFile(song); err != nil || string(got) != "protected audio" {
		t.Fatalf("append-only file changed: %q, %v", got, err)
	}
}

func TestSpotDLDepartureRequiresFileIdentity(t *testing.T) {
	const departedID = "1111111111111111111111"
	const unrelatedID = "2222222222222222222222"
	for _, tc := range []struct {
		name, taggedID                 string
		statePath, shared, wantRemoval bool
	}{
		{name: "unrelated same filename", taggedID: unrelatedID},
		{name: "untagged same filename"},
		{name: "legacy Spotify tag", taggedID: departedID, wantRemoval: true},
		{name: "stored ID and path", statePath: true, wantRemoval: true},
		{name: "conflicting tag and stored path", taggedID: unrelatedID, statePath: true},
		{name: "same file claimed by current snapshot", taggedID: departedID, shared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := t.TempDir()
			probe := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", fmt.Sprintf(`{"format":{"tags":{"spotify_id":%q}}}`, tc.taggedID))
			if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(probe), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			playlist := serveSpotDLPlaylist(t, `{"length":1,"contents":{"items":[{"uri":"spotify:track:2222222222222222222222"}]}}`)
			audio := filepath.Join(root, "Artist - Song.m4a")
			stageTestWrite(t, audio, "original audio")
			departed := json.RawMessage(`{"song_id":"1111111111111111111111","name":"Song","artist":"Artist"}`)
			currentSong := json.RawMessage(`{"song_id":"2222222222222222222222"}`)
			if tc.shared {
				currentSong = json.RawMessage(`{"song_id":"2222222222222222222222","name":"Song","artist":"Artist"}`)
			}
			old := spotDLSnapshot{Query: []string{playlist}, Songs: []json.RawMessage{departed}}
			current := spotDLSnapshot{Query: []string{playlist}, Songs: []json.RawMessage{currentSong}}
			state := spotifySyncState{}
			if tc.statePath {
				state.Entries = map[string]spotifyStateEntry{departedID: {LocalPath: filepath.Base(audio)}}
			}
			asked := false
			opts := SyncOptions{ConfirmSongChanges: func(string, bool) (bool, error) {
				asked = true
				return true, nil
			}}
			NewSyncer(nil, nil, nil).retainSpotDLSongs(context.Background(), config.Source{URL: playlist}, root, old, &current, state, opts, &sourceRunOutcome{})
			if asked != tc.wantRemoval {
				t.Fatalf("confirmation requested = %v, want %v", asked, tc.wantRemoval)
			}
			if tc.wantRemoval {
				stageTestAbsent(t, audio)
				if len(current.Songs) != 1 {
					t.Fatalf("removed song remains in snapshot: %+v", current)
				}
			} else if stageTestRead(t, audio) != "original audio" || len(current.Songs) != 2 || !bytes.Equal(current.Songs[1], departed) {
				t.Fatalf("unverified or shared song was changed: %+v", current)
			}
		})
	}
}

func TestSpotDLKeepsFileWithAliasedOwners(t *testing.T) {
	const departedID = "1111111111111111111111"
	const retainedID = "2222222222222222222222"
	for _, mode := range []string{"stored owner", "current snapshot", "playlist member", "case alias", "case distinct"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			audio := filepath.Join(root, "Artist - Song.m4a")
			stageTestWrite(t, audio, "original audio")
			alias := filepath.Join(root, "Artist - Alias.m4a")
			if strings.HasPrefix(mode, "case ") {
				alias = filepath.Join(root, "artist - song.m4a")
				_, err := os.Stat(alias)
				if mode == "case alias" && os.IsNotExist(err) || mode == "case distinct" && err == nil {
					t.Skip("case behavior is unavailable on this filesystem")
				}
				if mode == "case distinct" {
					stageTestWrite(t, alias, "distinct audio")
				}
			} else if err := os.Link(audio, alias); err != nil {
				t.Fatal(err)
			}
			probe := t.TempDir()
			if err := os.WriteFile(filepath.Join(probe, "ffprobe"), []byte(`#!/bin/sh
printf '%s\n' '{"format":{"tags":{"spotify_id":"1111111111111111111111"}}}'
`), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", probe+string(os.PathListSeparator)+os.Getenv("PATH"))
			playlist := serveSpotDLPlaylist(t, `{"length":1,"contents":{"items":[{"uri":"spotify:track:2222222222222222222222"}]}}`)
			departed := json.RawMessage(`{"song_id":"1111111111111111111111","name":"Song","artist":"Artist"}`)
			retained := json.RawMessage(`{"song_id":"2222222222222222222222","name":"Alias","artist":"Artist"}`)
			old := spotDLSnapshot{Query: []string{playlist}, Songs: []json.RawMessage{departed}}
			current := spotDLSnapshot{Query: []string{playlist}}
			state := spotifySyncState{}
			switch mode {
			case "current snapshot":
				current.Songs = []json.RawMessage{retained}
			case "playlist member":
				old.Songs = append(old.Songs, retained)
			default:
				state.Entries = map[string]spotifyStateEntry{
					departedID: {LocalPath: filepath.Base(audio)},
					retainedID: {LocalPath: filepath.Base(alias)},
				}
			}
			offered := false
			opts := SyncOptions{ConfirmSongChanges: func(string, bool) (bool, error) {
				offered = true
				return true, nil
			}}
			NewSyncer(nil, nil, nil).retainSpotDLSongs(context.Background(), config.Source{URL: playlist}, root, old, &current, state, opts, &sourceRunOutcome{})
			if mode == "case distinct" {
				if !offered || stageTestRead(t, alias) != "distinct audio" {
					t.Fatal("case-sensitive distinct file was treated as shared")
				}
				stageTestAbsent(t, audio)
			} else if offered || stageTestRead(t, audio) != "original audio" || stageTestRead(t, alias) != "original audio" {
				t.Fatal("a shared file was offered for removal or changed")
			}
		})
	}
}
