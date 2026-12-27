//go:build darwin || linux

package librarysync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/adapters/deemix"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

func phoneFixture(t *testing.T, spotify bool) config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	scratch, library := publishRoots(t)
	cfg.Defaults.StateDir = filepath.Join(filepath.Dir(scratch), "state")
	if err := os.Mkdir(cfg.Defaults.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	s := config.Source{TargetDir: scratch, Enabled: true}
	if spotify {
		s.ID, s.Type, s.Adapter.Kind = "spotify-demo", config.SourceTypeSpotify, "deemix"
		s.URL, s.StateFile = "https://open.spotify.com/playlist/0123456789ABCDEFGHIJK9", "demo.spotify"
	} else {
		s.ID, s.Type, s.Adapter.Kind = "demo-set", config.SourceTypeSoundCloud, "scdl"
		s.URL, s.StateFile, s.Sync.AppendOnly = "https://soundcloud.com/demo/sets/music/s-example", "demo-set.sync.scdl", true
	}
	cfg.Sources = []config.Source{s}
	cfg.LibrarySync = &config.LibrarySyncConfig{Root: library, PublishSource: s.ID}
	return cfg
}

func TestPhoneSourceValidation(t *testing.T) {
	for _, spotify := range []bool{false, true} {
		cfg := phoneFixture(t, spotify)
		s := cfg.Sources[0]
		if err := ValidatePhoneConfig(cfg, s.ID); err != nil {
			t.Fatal(err)
		}
		for _, change := range []func(*config.Config){
			func(c *config.Config) { c.LibrarySync.PublishSource = "" },
			func(c *config.Config) { c.Sources[0].Enabled = false },
			func(c *config.Config) { c.Sources[0].Sync.AppendOnly = !s.Sync.AppendOnly },
			func(c *config.Config) { c.Sources[0].URL = "https://soundcloud.com/demo/likes" },
			func(c *config.Config) { c.Sources[0].URL = "https://soundcloud.com/demo/sets/music?foo=bar" },
			func(c *config.Config) { c.Sources[0].Adapter.Kind = "spotdl" },
			func(c *config.Config) { c.Sources = append(c.Sources, s) },
			func(c *config.Config) { c.Sources[0].StateFile = "../" + s.StateFile },
			func(c *config.Config) { c.Sources[0].TargetDir = c.LibrarySync.Root },
			func(c *config.Config) { c.Rekordbox = &config.RekordboxConfig{} },
		} {
			bad := cfg
			lib := *cfg.LibrarySync
			bad.LibrarySync, bad.Sources = &lib, []config.Source{s}
			change(&bad)
			if ValidatePhoneConfig(bad, s.ID) == nil {
				t.Fatalf("accepted unsafe config %+v", bad)
			}
		}
		if err := os.Symlink(s.TargetDir, filepath.Join(cfg.Defaults.StateDir, s.StateFile+".lock")); err != nil {
			t.Fatal(err)
		}
		if ValidatePhoneConfig(cfg, s.ID) == nil {
			t.Fatal("accepted linked lock")
		}
	}
}

func TestPhoneCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, name := range []string{"UDL_SPOTIFY_CLIENT_ID", "UDL_SPOTIFY_CLIENT_SECRET", "UDL_DEEMIX_ARL", "SCDL_CLIENT_ID"} {
		t.Setenv(name, "")
	}
	set, playlist := phoneFixture(t, false).Sources[0], phoneFixture(t, true).Sources[0]
	if phoneCredentials(set, true) == nil || phoneCredentials(playlist, true) == nil {
		t.Fatal("accepted missing credentials")
	}
	for _, name := range []string{"spotify-client-id", "spotify-client-secret", "soundcloud-client-id"} {
		putFile(t, dir, name, "fixture\n")
	}
	if phoneCredentials(set, true) != nil || phoneCredentials(playlist, true) != nil || phoneCredentials(playlist, false) == nil {
		t.Fatal("unexpected credential requirements")
	}
	putFile(t, dir, "deezer-arl", "fixture\n")
	if phoneCredentials(playlist, false) != nil {
		t.Fatal("refused systemd credentials")
	}
	t.Setenv("UDL_DEEMIX_ARL", "override")
	if phoneCredentials(playlist, false) == nil {
		t.Fatal("accepted environment ARL")
	}
	t.Setenv("UDL_SPOTIFY_CLIENT_ID", "override")
	t.Setenv("UDL_SPOTIFY_CLIENT_SECRET", "override")
	if phoneCredentials(playlist, true) == nil {
		t.Fatal("accepted environment app credentials")
	}
	putFile(t, dir, "scdl/scdl.cfg", "[scdl]\nauth_token = fixture\n")
	if phoneCredentials(set, true) == nil {
		t.Fatal("accepted scdl.cfg sign-in")
	}
}

type phoneTransport func(*http.Request) (*http.Response, error)

func (f phoneTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPhoneSelectedSpotify(t *testing.T) {
	for _, bin := range []string{"ffprobe", "ffmpeg", "sh"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " is unavailable")
		}
	}
	const known, fresh, unknown, existing = "0123456789ABCDEFGHIJK0", "0123456789ABCDEFGHIJK1", "0123456789ABCDEFGHIJK2", "0123456789ABCDEFGHIJK3"
	cfg := phoneFixture(t, true)
	s := cfg.Sources[0]
	root := filepath.Dir(s.TargetDir)
	putFile(t, cfg.Defaults.StateDir, s.StateFile, existing+"\tpath=Existing.mp3\n")
	putFile(t, cfg.LibrarySync.Root, s.ID+"/Existing.mp3", "existing")
	creds := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", creds)
	for _, name := range []string{"UDL_SPOTIFY_CLIENT_ID", "UDL_SPOTIFY_CLIENT_SECRET", "UDL_DEEMIX_ARL"} {
		t.Setenv(name, "")
	}
	for _, name := range []string{"spotify-client-id", "spotify-client-secret", "deezer-arl"} {
		putFile(t, creds, name, "fixture\n")
	}
	t.Setenv("FIXTURES", root)
	t.Setenv("TMPDIR", root)
	t.Setenv("HOME", filepath.Join(root, "home"))
	audio := filepath.Join(root, "recording.mp3")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=5", "-metadata", "TSRC=USABC2600001", audio).CombinedOutput(); err != nil {
		t.Fatalf("audio: %v %s", err, out)
	}
	bin := putFile(t, root, "deemix", `#!/bin/sh
set -eu
case "$PWD" in "$TMPDIR"/udl-deemix-spotify-demo-*) ;; *) exit 1 ;; esac
test "$4" = "--portable"
test "$(cat .arl)" = fixture && test "$(cat config/.arl)" = fixture
grep -q '"clientId": "fixture"' config/spotify/config.json
grep -q '"clientSecret": "fixture"' config/spotify/config.json
echo "$PWD" > "$FIXTURES/runtime"
echo "$1" >> "$FIXTURES/calls"
mkdir -p "$3/Artist/Album"
cp "$FIXTURES/recording.mp3" "$3/Artist/Album/Result.mp3"
`)
	if err := os.Chmod(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UDL_DEEMIX_BIN", bin)
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	title := "Example"
	transfers := 0
	var published bool
	http.DefaultTransport = phoneTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Host {
		case "open.spotify.com":
			body = `<script id="__NEXT_DATA__">{"props":{"pageProps":{"state":{"settings":{"session":{"accessToken":"fixture"}}}}}}</script>`
		case "spclient.wg.spotify.com":
			var items []map[string]string
			for _, id := range []string{known, fresh, unknown, existing, fresh} {
				items = append(items, map[string]string{"uri": "spotify:track:" + id})
			}
			data, _ := json.Marshal(items)
			body = fmt.Sprintf(`{"length":5,"contents":{"pos":0,"items":%s}}`, data)
		case "accounts.spotify.com":
			body = `{"access_token":"fixture"}`
		case "api.spotify.com":
			switch filepath.Base(r.URL.Path) {
			case fresh:
				if published {
					t.Fatal("requested metadata for a receipt")
				}
				body = fmt.Sprintf(`{"id":%q,"name":%q,"artists":[{"name":"Sample"}],"duration_ms":5000,"external_ids":{"isrc":"USABC2600001"}}`, fresh, title)
			case unknown:
				return nil, errors.New("metadata unavailable")
			default:
				t.Fatal("requested metadata for an existing recording")
			}
		case "api.deezer.com":
			transfers++
			body = `{"id":2}`
		default:
			t.Fatalf("unexpected provider or playback request to %s", r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	syncer := engine.NewSyncer(map[string]engine.Adapter{"deemix": deemix.New()}, engine.NewSubprocessRunner(nil, io.Discard, io.Discard), nil)
	ctx := context.Background()
	empty, _ := engine.NewPublicationRequest(s, "", nil, io.Discard)
	if empty.BindPhone(cfg, s) == nil {
		t.Fatal("accepted missing Mac history")
	}
	for _, req := range []*engine.PublicationRequest{nil, empty} {
		if _, err := PublishPhone(ctx, cfg, s.ID, syncer, req); err == nil {
			t.Fatal("accepted implicit transfer or missing history")
		}
	}
	data, _ := json.Marshal(engine.PhoneHistory{SourceID: s.ID, Binding: engine.PhoneBinding(s), IDs: []string{known}})
	if err := engine.UpdatePhoneHistory(cfg, s, bytes.NewReader(data), true); err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	run := func(rev string, ids ...string) (Publication, error) {
		events.Reset()
		req, err := engine.NewPublicationRequest(s, rev, ids, &events)
		if err != nil {
			t.Fatal(err)
		}
		if err = req.BindPhone(cfg, s); err != nil {
			t.Fatal(err)
		}
		return PublishPhone(ctx, cfg, s.ID, syncer, req)
	}
	discover := func(status string) string {
		t.Helper()
		if _, err := run(""); err != nil {
			t.Fatal(err)
		}
		var got []string
		d := json.NewDecoder(&events)
		for {
			var e struct {
				Type, Status, Revision string
				Count                  int
			}
			if err := d.Decode(&e); err != nil {
				t.Fatal(err)
			}
			if e.Type == "complete" {
				if e.Count != 5 || len(e.Revision) != 64 || !slices.Equal(got, []string{"present", status, "unknown", "present", "repeat"}) {
					t.Fatalf("discovery %v %+v", got, e)
				}
				return e.Revision
			}
			got = append(got, e.Status)
		}
	}
	revision := discover("new")
	for _, id := range []string{known, existing, unknown, "0123456789ABCDEFGHIJK8"} {
		if _, err := run(revision, id); err == nil {
			t.Fatalf("accepted %s", id)
		}
	}
	title = "Changed"
	if _, err := run(revision, fresh); !errors.Is(err, engine.ErrDiscoveryChanged) {
		t.Fatalf("stale revision: %v", err)
	}
	if transfers != 0 {
		t.Fatal("downloaded before valid selection")
	}
	out, err := run(discover("new"), fresh)
	if err != nil || len(out.Tracks) != 2 || out.SourceID != s.ID {
		t.Fatalf("selected publication %+v %v", out, err)
	}
	for i, row := range out.Tracks {
		if row.SpotifyID != fresh || row.Position != []int{2, 5}[i] || row.Outcome != "new" || row.Publication != "published" || row.Playback != "unavailable" || row.AudioID != "" {
			t.Fatalf("row %+v", row)
		}
	}
	published = true
	discover("present")
	var buf bytes.Buffer
	if err := engine.PhoneHandoff(cfg, s, []string{"manifest"}, &buf); err != nil {
		t.Fatal(err)
	}
	var m engine.PhoneManifest
	if json.Unmarshal(buf.Bytes(), &m) != nil || len(m.Files) != 1 || m.Files[0].ID != fresh || m.Files[0].Position != 2 || m.Files[0].Path != "Result ["+fresh+"].mp3" || m.Files[0].SHA256 != out.Tracks[0].SHA256 {
		t.Fatal("invalid receipt", buf.String())
	}
	runtime := strings.TrimSpace(readFile(t, filepath.Join(root, "runtime")))
	if _, err := os.Stat(runtime); !os.IsNotExist(err) || runtime == "" {
		t.Fatal("deemix runtime credentials left behind")
	}
	if transfers != 1 || readFile(t, filepath.Join(root, "calls")) != "https://www.deezer.com/track/2\n" {
		t.Fatal("unexpected download count")
	}
}

func TestPhoneSetM4A(t *testing.T) {
	cfg := phoneFixture(t, false)
	source := cfg.Sources[0]
	const name = "Audio [27].m4a"
	ctx := context.Background()
	_, sum := writeFixture(t, source.TargetDir, name, []byte("recording"))
	if _, err := PublishTrack(ctx, source.TargetDir, cfg.LibrarySync.Root, source.ID, name, sum); err == nil {
		t.Fatal("ordinary publication accepted a set M4A")
	}
	history, _ := json.Marshal(engine.PhoneHistory{SourceID: source.ID, Binding: engine.PhoneBinding(source), IDs: []string{"12"}})
	if err := engine.UpdatePhoneHistory(cfg, source, bytes.NewReader(history), true); err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	observe := func(revision string, ids []string) {
		t.Helper()
		req, err := engine.NewPublicationRequest(source, revision, ids, &events)
		if err != nil {
			t.Fatal(err)
		}
		if err := req.BindPhone(cfg, source); err != nil {
			t.Fatal(err)
		}
		if err := req.Observe("27", "Audio", "Artist", 5000, "new"); err != nil {
			t.Fatal(err)
		}
		if err := req.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	observe("", nil)
	var complete struct{ Revision string }
	d := json.NewDecoder(&events)
	if d.Decode(new(any)) != nil || d.Decode(&complete) != nil {
		t.Fatal("missing discovery revision")
	}
	observe(complete.Revision, []string{"27"})
	track := engine.VerifiedTrack{SpotifyPlaylistTrack: engine.SpotifyPlaylistTrack{ID: "27", Position: 1, Title: "Audio", Artist: "Artist"}, Media: engine.VerifiedMedia{Path: name, Size: 9, SHA256: sum}}
	row, err := publishPhoneTrack(ctx, cfg, source, track)
	if err != nil || row.Outcome != "new" || row.SoundCloudID != "27" || row.SpotifyID != "" || row.Playback != "unavailable" {
		t.Fatalf("published row %+v: %v", row, err)
	}
	if readFile(t, filepath.Join(cfg.LibrarySync.Root, source.ID, name)) != "recording" {
		t.Fatal("unexpected M4A contents")
	}
}
