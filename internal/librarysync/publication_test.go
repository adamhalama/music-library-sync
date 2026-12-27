package librarysync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

func TestPublicationScanner(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scratch, lib, state, ctrl := filepath.Join(base, "scratch"), filepath.Join(base, "library"), filepath.Join(base, "state"), filepath.Join(base, "control")
	sub, rootLink, ctrlLink := filepath.Join(lib, "sub"), filepath.Join(base, "scratch-link"), filepath.Join(ctrl, "lock-link")
	stateLock, stateVer := filepath.Join(state, "playlist.spotify.lock"), filepath.Join(state, "playlist.spotify.verified.json")
	pass := putFile(t, ctrl, "password", "secret\n")
	for _, err := range []error{os.MkdirAll(scratch, 0o755), os.MkdirAll(sub, 0o755), os.MkdirAll(lib+" ", 0o755), os.MkdirAll(state, 0o755), os.Symlink(scratch, rootLink), os.Symlink(putFile(t, ctrl, "real", ""), ctrlLink)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*config.Config, *string)
		wantOK bool
	}{
		{"opt-in allowed", func(c *config.Config, _ *string) { c.LibrarySync.Syncthing.FolderID = "ignored" }, true},
		{"missing opt-in", func(c *config.Config, _ *string) { c.LibrarySync.PublishSource = "" }, false},
		{"wrong source", func(_ *config.Config, id *string) { *id = "other" }, false},
		{"disabled source", func(c *config.Config, _ *string) { c.Sources[0].Enabled = false }, false},
		{"wrong adapter", func(c *config.Config, _ *string) { c.Sources[0].Adapter.Kind = "spotdl" }, false},
		{"extra source", func(c *config.Config, _ *string) { c.Sources = append(c.Sources, c.Sources[0]) }, false},
		{"overlapping roots", func(c *config.Config, _ *string) { c.Sources[0].TargetDir = sub }, false},
		{"non-canonical root", func(c *config.Config, _ *string) { c.LibrarySync.Root += "/" }, false},
		{"trimmed root", func(c *config.Config, _ *string) { c.LibrarySync.Root += " " }, false},
		{"trimmed lock", func(c *config.Config, _ *string) { c.LibrarySync.Navidrome.ScanLock = ctrlLink + " " }, false},
		{"trimmed state", func(c *config.Config, _ *string) { c.Sources[0].StateFile = " playlist.spotify" }, false},
		{"symlink root", func(c *config.Config, _ *string) { c.Sources[0].TargetDir = rootLink }, false},
		{"symlink control", func(c *config.Config, _ *string) { c.LibrarySync.Navidrome.ScanLock = ctrlLink }, false},
		{"conflicting lock and state", func(c *config.Config, _ *string) { c.LibrarySync.Navidrome.ScanLock = stateLock }, false},
		{"conflicting password and verified", func(c *config.Config, _ *string) { c.LibrarySync.Navidrome.PasswordFile = stateVer }, false},
		{"invalid state name", func(c *config.Config, _ *string) { c.Sources[0].StateFile = "playlist.txt" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Defaults.StateDir = state
			cfg.LibrarySync = &config.LibrarySyncConfig{PublishSource: "playlist", Root: lib, Navidrome: config.LibraryNavidrome{URL: "http://127.0.0.1:4533", Username: "music", PasswordFile: pass, ScanLock: filepath.Join(ctrl, "scan.lock")}}
			cfg.Sources = []config.Source{{ID: "playlist", Enabled: true, Type: config.SourceTypeSpotify, Adapter: config.AdapterSpec{Kind: "deemix"}, URL: "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M", StateFile: "playlist.spotify", TargetDir: scratch}}
			id := "playlist"
			tc.mutate(&cfg, &id)
			scanner, err := publicationScanner(cfg, id)
			if (err == nil) != tc.wantOK || (tc.wantOK && scanner.settings.Syncthing != (config.LibrarySyncthing{})) {
				t.Fatalf("publicationScanner() = %+v, %v; wantOK = %v", scanner.settings.Syncthing, err, tc.wantOK)
			}
		})
	}
}

func TestConfirmPlayback(t *testing.T) {
	payload := []byte("verified-audio-bytes")
	sum := sha256.Sum256(payload)
	media := engine.VerifiedMedia{Path: "track.mp3", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(payload)), ISRC: "USRC17607839"}
	song := indexedSong{ID: "audio_1", ISRC: []string{"US-RC-17607839"}, Size: media.Size}
	for _, tc := range []struct {
		name, wantState, wantID, mime string
		scanBusy, searchFail          bool
		pages                         [][]indexedSong
		status                        int
		body                          []byte
		wantStream                    int32
	}{
		{name: "valid raw stream", wantState: "available", wantID: "audio_1", pages: [][]indexedSong{{song}}, status: http.StatusOK, mime: "audio/mpeg", body: payload, wantStream: 1},
		{name: "ambiguous across pages", wantState: "unavailable", pages: [][]indexedSong{{song}, {{ID: "audio_2", ISRC: []string{media.ISRC}, Size: media.Size}}}},
		{name: "no indexed song", wantState: "pending"},
		{name: "stream unavailable", wantState: "unavailable", pages: [][]indexedSong{{song}}, status: http.StatusServiceUnavailable, mime: "audio/mpeg", body: payload, wantStream: 1},
		{name: "wrong bytes", wantState: "unavailable", pages: [][]indexedSong{{song}}, status: http.StatusOK, mime: "audio/mpeg", body: []byte("tampered-audio-bytes"), wantStream: 1},
		{name: "wrong mime", wantState: "unavailable", pages: [][]indexedSong{{song}}, status: http.StatusOK, mime: "text/plain", body: payload, wantStream: 1},
		{name: "stream error payload", wantState: "unavailable", pages: [][]indexedSong{{song}}, status: http.StatusOK, mime: "application/json", body: []byte(`{"subsonic-response":{"status":"failed"}}`), wantStream: 1},
		{name: "search error payload", wantState: "unavailable", searchFail: true},
		{name: "timeout pending", wantState: "pending", scanBusy: true},
		{name: "unsafe audioId", wantState: "unavailable", pages: [][]indexedSong{{{ID: "../escape", ISRC: []string{media.ISRC}, Size: media.Size}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var streamCalls atomic.Int32
			_, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
				assertAuth(t, r)
				switch r.URL.Path {
				case "/rest/startScan", "/rest/getScanStatus":
					writeNavidrome(w, tc.scanBusy)
				case "/rest/search3":
					var page []indexedSong
					if i, _ := strconv.Atoi(r.URL.Query().Get("songOffset")); !tc.searchFail && i < len(tc.pages) {
						page = tc.pages[i]
					}
					status := map[bool]string{false: "ok", true: "failed"}[tc.searchFail]
					_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": map[string]any{"status": status, "searchResult3": map[string]any{"song": page}}})
				case "/rest/stream":
					streamCalls.Add(1)
					if r.URL.Query().Get("format") != "raw" || r.URL.Query().Get("id") != song.ID {
						t.Errorf("unexpected stream query %q", r.URL.RawQuery)
					}
					w.Header().Set("Content-Type", tc.mime)
					w.WriteHeader(tc.status)
					_, _ = w.Write(tc.body)
				default:
					t.Errorf("unexpected path %q", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}, ScanOptions{})
			timeout := map[bool]time.Duration{false: time.Second, true: 40 * time.Millisecond}[tc.scanBusy]
			results := map[string]PublishedTrack{"t1": {SpotifyID: "t1", Publication: "published", Playback: "unavailable"}}
			scanner.confirmPlayback(context.Background(), map[string]engine.VerifiedMedia{"t1": media}, results, timeout)
			if got := results["t1"]; got.Playback != tc.wantState || got.AudioID != tc.wantID || streamCalls.Load() != tc.wantStream {
				t.Fatalf("got %+v (streams=%d), want %q/%q (streams=%d)", got, streamCalls.Load(), tc.wantState, tc.wantID, tc.wantStream)
			}
		})
	}
}
