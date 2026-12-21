package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/librarysync"
)

type publicationTransport func(*http.Request) (*http.Response, error)

func (f publicationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVerifiedPublisher(t *testing.T) {
	for _, tool := range []string{"ffprobe", "ffmpeg", "sh"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"state", "scratch", "music/spotify-demo"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel string, data []byte) string {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.WriteFile(path, data, 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ids := []string{"0123456789ABCDEFGHIJK0", "0123456789ABCDEFGHIJK1", "0123456789ABCDEFGHIJK2"}
	titles := []string{"First", "Second", "Third"}
	files := map[string][]byte{}
	for i, title := range titles {
		name := filepath.Join(root, title+".mp3")
		cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=5", 440+i*100), "-metadata", "artist=Demo", "-metadata", "title="+title, "-metadata", fmt.Sprintf("TSRC=USABC260000%d", i), name)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate audio: %v %s", err, out)
		}
		files[title], err = os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
	}
	write("scratch/Second.mp3", files["Second"])
	write("music/spotify-demo/Second.mp3", files["Second"])
	// First has a state row but its scratch file is missing.
	state := write("state/demo.spotify", []byte(ids[0]+"\tpath=First.mp3\n"+ids[1]+"\tpath=Second.mp3\n"))
	t.Setenv("UDL_SPOTIFY_CLIENT_ID", "fixture")
	t.Setenv("UDL_SPOTIFY_CLIENT_SECRET", "fixture")
	t.Setenv("UDL_DEEMIX_ARL", "fixture")
	t.Setenv("UDL_NAVIDROME_PASSWORD", "fixture")
	t.Setenv("FIXTURES", root)
	t.Setenv("UDL_DEEMIX_BIN", write("deemix", []byte(`#!/bin/sh
echo "$1" >> "$FIXTURES/calls"
echo '{"type":"progress","bytes":999999,"credential":"private"}' >&2
case "$1" in
  https://www.deezer.com/track/1) cp "$FIXTURES/First.mp3" "$3/Generated.mp3" ;;
  https://www.deezer.com/track/3) if [ -f "$FIXTURES/alias" ]; then
    cp "$FIXTURES/Third.mp3" "$3/second.mp3"
  else
    cp "$FIXTURES/First.mp3" "$3/Wrong.mp3"
  fi ;;
  *) exit 1 ;;
esac
`)))
	endpoint := "http://fixture.invalid"
	configPath := write("config.yaml", []byte(fmt.Sprintf(`version: 1
defaults:
  state_dir: %[1]s/state
sources:
  - id: spotify-demo
    enabled: true
    type: spotify
    url: https://open.spotify.com/playlist/0123456789ABCDEFGHIJK9
    target_dir: %[1]s/scratch
    state_file: demo.spotify
    adapter: {kind: deemix}
library_sync:
  publish_source: spotify-demo
  root: %[1]s/music
  navidrome:
    url: %[2]s
    username: demo
    scan_lock: %[1]s/state/scan.lock
`, root, endpoint)))
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	incomplete, failScan, empty := false, false, false
	order := []string{ids[0], ids[1], ids[2], ids[0]}
	var interrupt context.CancelFunc
	durations := []int{5000, 5000, 5000}
	var transfers int
	var stream *bytes.Buffer
	http.DefaultTransport = publicationTransport(func(r *http.Request) (*http.Response, error) {
		if interrupt != nil && r.URL.Path == "/rest/startScan" {
			interrupt()
			return nil, context.Canceled
		}
		var body string
		ct := "application/json"
		switch r.URL.Host {
		case "open.spotify.com":
			body = `<script id="__NEXT_DATA__">{"props":{"pageProps":{"state":{"settings":{"session":{"accessToken":"fixture"}}}}}}</script>`
		case "spclient.wg.spotify.com":
			var items []map[string]string
			for _, id := range order {
				items = append(items, map[string]string{"uri": "spotify:track:" + id})
			}
			if incomplete {
				items = nil
			}
			if empty {
				body = `{"length":0,"contents":{"pos":0,"items":[]}}`
				break
			}
			data, _ := json.Marshal(items)
			body = fmt.Sprintf(`{"length":4,"contents":{"pos":0,"items":%s}}`, data)
		case "accounts.spotify.com":
			body = `{"access_token":"fixture"}`
		case "api.spotify.com":
			id := filepath.Base(r.URL.Path)
			i := int(id[len(id)-1] - '0')
			if stream != nil && i == 1 && !strings.Contains(stream.String(), ids[0]) {
				t.Error("first metadata row was buffered")
			}
			body = fmt.Sprintf(`{"id":%q,"name":%q,"artists":[{"name":"Demo"}],"duration_ms":%d,"external_ids":{"isrc":"USABC260000%d"}}`, id, titles[i], durations[i], i)
		case "api.deezer.com":
			transfers++
			body = fmt.Sprintf(`{"id":%d}`, 1+r.URL.Path[len(r.URL.Path)-1]-'0')
		case "fixture.invalid":
			transfers++
			body = `{"subsonic-response":{"status":"ok","scanStatus":{"scanning":false}}}`
			if failScan {
				body = `{"subsonic-response":{"status":"failed"}}`
			} else if r.URL.Path == "/rest/search3" {
				songs := []map[string]any{}
				if r.URL.Query().Get("songOffset") == "0" {
					for i, title := range titles[:2] {
						songs = append(songs, map[string]any{"id": title, "isrc": []string{fmt.Sprintf("USABC260000%d", i)}, "size": len(files[title])})
					}
				}
				data, _ := json.Marshal(songs)
				body = fmt.Sprintf(`{"subsonic-response":{"status":"ok","searchResult3":{"song":%s}}}`, data)
			} else if r.URL.Path == "/rest/stream" {
				ct = "audio/mpeg"
				body = string(files[r.URL.Query().Get("id")])
			}
		default:
			return nil, fmt.Errorf("unexpected request to %s", r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	run := func(outcome, playback string) {
		t.Helper()
		code, out, log, err := runLibraryCLI(configPath, "", "publish", "spotify-demo")
		if strings.Contains(log, `"type":"progress"`) {
			t.Fatal("unselected publication emitted progress")
		}
		if outcome == "" {
			if code == 0 || out != "" {
				t.Fatalf("expected refusal, got %d %q", code, out)
			}
			return
		}
		var result librarysync.Publication
		if err != nil || code != 0 || json.Unmarshal([]byte(out), &result) != nil || result.SourceID != "spotify-demo" || len(result.Tracks) != 4 || strings.Contains(out, root) || strings.Contains(out, "fixture") {
			t.Fatalf("result %d %q %v", code, out, err)
		}
		t.Log(out)
		for i, row := range result.Tracks {
			if row.Title != titles[i%3] || row.Artist != "Demo" || row.Position != i+1 || row.SpotifyID != ids[i%3] || row.Outcome != []string{outcome, "present", "failed", outcome}[i] {
				t.Fatalf("wrong row %+v", row)
			}
			if i == 2 {
				if row.Publication != "unpublished" || row.AudioID != "" || row.Playback != "unavailable" {
					t.Fatal(row)
				}
			} else if row.Publication != "published" || row.Playback != playback || (row.AudioID != "") != (playback == "available") || row.SHA256 != fmt.Sprintf("%x", sha256.Sum256(files[titles[i%3]])) {
				t.Fatal(row)
			}
		}
	}
	release, busy, err := engine.TryLockSourceState(state)
	if err != nil || busy {
		t.Fatal(err)
	}
	run("", "")
	release()
	t.Run("selection", func(t *testing.T) {
		const source = "spotify-demo"
		discover := func(last string) string {
			t.Helper()
			stream = new(bytes.Buffer)
			cmd := newRootCommand(&AppContext{IO: IOStreams{Out: stream, ErrOut: io.Discard}})
			cmd.SetArgs([]string{"--config", configPath, "library", "discover", source})
			err := cmd.Execute()
			out := stream.String()
			stream = nil
			if err != nil {
				t.Fatal(err)
			}
			return discoveryRevision(t, out, source, append(ids, ids[0]), []string{"new", "present", last, "repeat"})
		}
		reject := func(input string) {
			t.Helper()
			if code, out, _, _ := runLibraryCLI(configPath, input, "publish", source, "--selection-stdin"); code == 0 || out != "" {
				t.Fatalf("accepted selection %q %s", input, out)
			}
		}
		durations[2] = 1200001
		reject(selectionJSON(discover("long"), ids[2]))
		durations[2] = 0
		reject(selectionJSON(discover("unknown"), ids[2]))
		durations[2] = 1200000
		stale := discover("new")
		durations[2] = 5000
		reject(selectionJSON(stale, ids[0]))
		rev := discover("new")
		for _, input := range []string{"", selectionJSON(rev, ids[0], ids[0]), selectionJSON(rev, ids[1]), selectionJSON(rev, ids[0], "0123456789ABCDEFGHIJK8")} {
			reject(input)
		}
		input := selectionJSON(rev, ids[0])
		order[1], order[2] = order[2], order[1]
		reject(input)
		order[1], order[2] = order[2], order[1]
		incomplete = true
		reject(input)
		incomplete = false
		if code, _, _, _ := runLibraryCLI(configPath, input, "publish", source, "--selection-stdin=false"); code == 0 {
			t.Fatal("disabled selection fell back to publish all")
		}
		for _, path := range []string{state + ".verified.json", filepath.Join(root, "calls")} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("discovery or refusal wrote publication state")
			}
		}
		if transfers != 0 {
			t.Fatal("discovery contacted download or playback service")
		}
		// A successful downloader exit with the wrong recording must still
		// report failure. Its raw diagnostics must never become progress.
		code, out, progress, err := runLibraryCLI(configPath, selectionJSON(rev, ids[2]), "publish", source, "--selection-stdin")
		if code != 0 || err != nil || !strings.Contains(out, `"outcome":"failed"`) {
			t.Fatal(out, err)
		}
		checkTransferEvents(t, progress, source, "spotifyId", ids[2], "failed", len(files["First"]))
		code, out, progress, err = runLibraryCLI(configPath, input, "publish", source, "--selection-stdin")
		var result librarysync.Publication
		if err != nil || code != 0 || json.Unmarshal([]byte(out), &result) != nil || len(result.Tracks) != 2 || result.Tracks[0].Position != 1 || result.Tracks[1].Position != 4 || result.Tracks[0].Outcome != "new" || result.Tracks[1].Playback != "available" {
			t.Fatalf("selected publication %v %s %s", err, out, progress)
		}
		checkTransferEvents(t, progress, source, "spotifyId", ids[0], "success", len(files["First"]))
		reject(input)
		code, out, _, err = runLibraryCLI(configPath, "", "discover", source)
		if err != nil || code != 0 {
			t.Fatal(err)
		}
		fresh := discoveryRevision(t, out, source, order, []string{"present", "present", "new", "repeat"})
		for _, bad := range []string{"", input, selectionJSON(fresh, ids[2]), selectionJSON(fresh, ids[1])} {
			if code, out, _, _ := runLibraryCLI(configPath, bad, "retry-playback", source); code == 0 || out != "" {
				t.Fatal("retried stale, new or unverified track", out)
			}
		}
		retry := selectionJSON(fresh, ids[0])
		for _, status := range []string{"unavailable", "available"} {
			failScan = status == "unavailable"
			code, out, progress, err = runLibraryCLI(configPath, retry, "retry-playback", source)
			if progress != "" {
				t.Fatal("playback retry reported a transfer", progress)
			}
			if err != nil || code != 0 || json.Unmarshal([]byte(out), &result) != nil || len(result.Tracks) != 2 || result.Tracks[0].Outcome != "present" || result.Tracks[1].Position != 4 || result.Tracks[1].Playback != status {
				t.Fatal(err, out)
			}
		}
		write("music/spotify-demo/First.mp3", files["Third"])
		if code, out, _, _ := runLibraryCLI(configPath, retry, "retry-playback", source); code == 0 || out != "" {
			t.Fatal("retried changed audio", out)
		}
		write("music/spotify-demo/First.mp3", files["First"])
		calls, _ := os.ReadFile(filepath.Join(root, "calls"))
		if string(calls) != "https://www.deezer.com/track/3\nhttps://www.deezer.com/track/1\n" {
			t.Fatalf("unapproved download: %s", calls)
		}
	})
	run("present", "available")
	// Recreate the crash window after the private record commits and before
	// the link into scratch. A retry must reuse the pinned bytes.
	pin := fmt.Sprintf(".udl-verified-%s-%x.tmp", ids[0], sha256.Sum256(files["First"]))
	if err := os.Rename(filepath.Join(root, "scratch/First.mp3"), filepath.Join(root, "scratch", pin)); err != nil {
		t.Fatal(err)
	}
	write("alias", nil)
	write("state/demo.spotify", []byte(ids[1]+"\tpath=Second.mp3\n"))
	ctx, cancel := context.WithCancel(context.Background())
	interrupt = cancel
	out := new(bytes.Buffer)
	cmd := newRootCommand(&AppContext{IO: IOStreams{Out: out, ErrOut: io.Discard}})
	cmd.SetArgs([]string{"--config", configPath, "library", "publish", "spotify-demo"})
	err = cmd.ExecuteContext(ctx)
	cancel()
	interrupt = nil
	if err == nil || out.Len() != 0 {
		t.Fatal("interrupted scan returned success")
	}
	t.Log("interrupted before scan, no result emitted")
	if data, err := os.ReadFile(filepath.Join(root, "scratch/First.mp3")); err != nil || !bytes.Equal(data, files["First"]) {
		t.Fatal("verified scratch link was not recovered")
	}
	t.Log("recovered verified recording without another download")
	before, err := os.ReadFile(state + ".verified.json")
	if err != nil {
		t.Fatal(err)
	}
	incomplete = true
	run("", "")
	after, _ := os.ReadFile(state + ".verified.json")
	if !bytes.Equal(before, after) {
		t.Fatal("partial fetch changed membership")
	}
	incomplete = false
	failScan = true
	run("present", "unavailable")
	failScan = false
	run("present", "available")
	empty = true
	code, output, _, err := runLibraryCLI(configPath, "", "publish", "spotify-demo")
	if err != nil || code != 0 || strings.TrimSpace(output) != `{"sourceId":"spotify-demo","tracks":[]}` {
		t.Fatalf("empty playlist: %q %v", output, err)
	}
	empty = false
	cfg, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	write("config.yaml", bytes.ReplaceAll(cfg, []byte("  publish_source: spotify-demo\n"), nil))
	run("", "")
	for _, title := range titles[:2] {
		data, err := os.ReadFile(filepath.Join(root, "music", "spotify-demo", title+".mp3"))
		if err != nil || !bytes.Equal(data, files[title]) {
			t.Fatal("rollback changed published bytes")
		}
	}
	t.Log("disabled publication refused, both files unchanged")
	calls, _ := os.ReadFile(filepath.Join(root, "calls"))
	if bytes.Count(calls, []byte("/track/1\n")) != 1 || bytes.Contains(calls, []byte("/track/2\n")) {
		t.Fatalf("unexpected adapter calls %s", calls)
	}
	if _, err := os.Stat(filepath.Join(root, "scratch/Wrong.mp3")); !os.IsNotExist(err) {
		t.Fatal("wrong recording accepted")
	}
}
