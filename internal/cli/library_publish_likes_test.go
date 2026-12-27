package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/librarysync"
)

// Run with a fresh scdl runtime cache. No HTTP request leaves the fixture.
func TestLikesPublicationHelper(t *testing.T) {
	if os.Getenv("LIKES_HELPER") != "1" {
		return
	}
	http.DefaultTransport = publicationTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "fixture.invalid" {
			return (policySoundCloudTransport{}).RoundTrip(r)
		}
		body := `{"subsonic-response":{"status":"failed"}}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	args := []string{"publish", engine.LikesSourceID}
	input := os.Getenv("LIKES_SELECTION")
	if input == "discover" {
		args[0] = "discover"
	} else if strings.HasPrefix(input, "retry:") {
		args[0] = "retry-playback"
		input = strings.TrimPrefix(input, "retry:")
	} else if input != "" {
		args = append(args, "--selection-stdin")
		if strings.HasPrefix(input, "approve:") {
			args = append(args, "--save-approval")
			input = strings.TrimPrefix(input, "approve:")
		}
	}
	code, out, progress, err := runLibraryCLI(os.Getenv("LIKES_CONFIG"), input, args...)
	fmt.Fprint(os.Stderr, progress)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	fmt.Print(out)
	os.Exit(code)
}

func TestLikesPublication(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe", "sh"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"state", "scratch", "music", "other"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	checkOrder := func(want ...string) {
		t.Helper()
		var rec struct {
			Order []string `json:"order"`
		}
		if err := json.Unmarshal([]byte(read("state/likes.scdl.verified.json")), &rec); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(rec.Order, want) {
			t.Fatalf("verified order = %v, want %v", rec.Order, want)
		}
	}
	cfg := fmt.Sprintf(`version: 1
defaults:
  state_dir: %[1]s/state
sources:
  - id: soundcloud-likes
    enabled: true
    type: soundcloud
    url: https://soundcloud.com/listener/likes
    target_dir: %[1]s/scratch
    state_file: likes.scdl
    adapter: {kind: scdl}
library_sync:
  publish_source: soundcloud-likes
  root: %[1]s/music
  navidrome:
    url: http://fixture.invalid
    username: demo
    scan_lock: %[1]s/state/scan.lock
`, root)
	t.Setenv("LIKES_CONFIG", write("config.yaml", cfg))
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("LIKES_HELPER", "1")
	t.Setenv("SCDL_CLIENT_ID", "test-client-id")
	t.Setenv("UDL_TEST_SC_RESOURCE", "https://soundcloud.com/listener")
	t.Setenv("UDL_NAVIDROME_PASSWORD", "fixture")
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	const newest = "9007199254740993"
	ids := []string{newest, "3", "2", "1"}
	var listing strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&listing, `{"id":%q,"title":"Title","uploader":"Artist","webpage_url":"https://soundcloud.com/artist/%s","ie_key":"Soundcloud"}`+"\n", id, id)
	}
	write("listing", listing.String())
	write("yt-dlp", `#!/bin/sh
for url do :; done
id=${url##*/}
case "$id" in
 likes)
   if [ -f "$HOME/list-error" ]; then
     echo 'private https://fixture.invalid/token' >&2
     echo '{"type":"progress","bytes":999999}' >&2
     exit 1
   fi
   cat "$HOME/listing";;
 3) printf '3\t1201\tLong\n';;
 *) printf '%s\t5\tTitle\n' "$id";;
esac
`)
	t.Setenv("UDL_SCDL_BIN", write("scdl", `#!/bin/sh
case "$1" in --version) echo 3.0.9; exit;; -h) echo --yt-dlp-args; exit;; esac
[ "$1" = -l ] || exit 1
id=${2##*/}
case "$PWD" in "$HOME"/scratch/.udl-stage-*) ;; *) exit 1;; esac
echo "$id" >> "$HOME/calls"
ls "$HOME"/state/*.approval.json > "$HOME/approval-before-transfer" 2>/dev/null
[ "$id" != 2 ] || [ -f "$HOME/retry" ] || exit 1
ext=mp3
[ "$id" != 1 ] || ext=flac
[ "$id" != 2 ] || ext=m4a
cp "$HOME/$id.$ext" "$PWD/" || exit 1
printf '"%s"\t"%s"\n' "$id" "$PWD/$id.$ext" > .udl-scdl-completed
`))
	digests := map[string]string{}
	for i, id := range ids {
		if id == "3" {
			continue
		}
		name := id + ".mp3"
		if id == "1" {
			name = "1.flac"
		}
		args := []string{"-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=5", 440+i*90)}
		if id == "2" {
			name = "2.m4a"
			args = append(args, "-f", "lavfi", "-i", "color=c=blue:s=64x64:d=0.04", "-map", "0:a", "-map", "1:v", "-c:a", "aac", "-c:v", "mjpeg", "-disposition:v", "attached_pic", "-metadata", "title=Original", "-movflags", "+faststart")
		}
		if out, err := exec.Command("ffmpeg", append(args, filepath.Join(root, name))...).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		digests[id] = fmt.Sprintf("%x", sha256.Sum256([]byte(read(name))))
	}
	run := func(outcomes ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestLikesPublicationHelper$")
		out, err := cmd.Output()
		if len(outcomes) == 0 {
			if err == nil || len(out) != 0 {
				t.Fatalf("expected refusal, got %q %v", out, err)
			}
			return
		}
		if e, ok := err.(*exec.ExitError); ok {
			t.Fatalf("%v %s", err, e.Stderr)
		}
		var result librarysync.Publication
		if err != nil || json.Unmarshal(out, &result) != nil || result.SourceID != engine.LikesSourceID || len(result.Tracks) != len(outcomes) || strings.Contains(string(out), "spotifyId") || strings.Contains(string(out), root) || strings.Contains(string(out), "fixture") || strings.Contains(string(out), ".mp3") {
			t.Fatalf("unexpected result %q %v", out, err)
		}
		var raw struct {
			Tracks []map[string]json.RawMessage `json:"tracks"`
		}
		if err := json.Unmarshal(out, &raw); err != nil {
			t.Fatal(err)
		}
		for i, row := range result.Tracks {
			fields := raw.Tracks[i]
			_, hasDigest := fields["sha256"]
			expectedFields := 7
			if hasDigest {
				expectedFields++
			}
			if hasDigest != (row.Publication == "published") || len(fields) != expectedFields {
				t.Fatalf("unexpected worker fields %v", fields)
			}
			if row.Position != i+1 || row.SoundCloudID != ids[i] || row.Outcome != outcomes[i] || row.Playback != "unavailable" || row.AudioID != "" {
				t.Fatal(row)
			}
			if row.Outcome == "present" || row.Outcome == "new" {
				if row.Publication != "published" || row.SHA256 != digests[ids[i]] {
					t.Fatal(row)
				}
			} else if row.Publication != "unpublished" || row.SHA256 != "" {
				t.Fatal(row)
			}
		}
	}
	t.Setenv("UDL_TEST_SC_MEMBERSHIP", `{"kind":"user","likes_count":4}`)
	for _, change := range [][2]string{{"publish_source: soundcloud-likes", ""}, {"enabled: true", "enabled: false"}, {"enabled: true", ""}, {"/scratch", "/music"}, {"/listener/likes", "/listener/sets/mix"}} {
		write("config.yaml", strings.Replace(cfg, change[0], change[1], 1))
		run()
	}
	write("config.yaml", cfg)
	for _, counts := range []string{`{"kind":"user"}`, `{"kind":"user","likes_count":5}`} {
		t.Setenv("UDL_TEST_SC_MEMBERSHIP", counts)
		run()
	}
	t.Setenv("UDL_TEST_SC_MEMBERSHIP", `{"kind":"user","likes_count":4}`)
	var progress bytes.Buffer
	selection := func(input string, success bool) string {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestLikesPublicationHelper$")
		cmd.Env = append(os.Environ(), "LIKES_SELECTION="+input)
		progress.Reset()
		cmd.Stderr = &progress
		out, err := cmd.Output()
		if success != (err == nil) || !success && len(out) > 0 {
			t.Fatalf("selection %q: %v %s", input, err, out)
		}
		return string(out)
	}
	rev := discoveryRevision(t, selection("discover", true), engine.LikesSourceID, ids, []string{"new", "long", "new", "new"})
	write("list-error", "")
	selection(selectionJSON(rev, "1"), false)
	if progress.String() != "selected publication failed\n" {
		t.Errorf("unexpected listing diagnostic %q", progress.String())
	}
	if err := os.Remove(filepath.Join(root, "list-error")); err != nil {
		t.Fatal(err)
	}
	selection(selectionJSON(rev, "1", "3"), false)
	{
		write("listing", strings.Replace(listing.String(), "https://soundcloud.com/artist/2", "", 1))

		missing := discoveryRevision(t, selection("discover", true), engine.LikesSourceID, ids, []string{"new", "long", "unknown", "new"})
		selection(selectionJSON(missing, "2"), false)
		write("listing", listing.String())
	}
	t.Setenv("UDL_TEST_SC_MEMBERSHIP", `{"kind":"user","likes_count":5}`)
	selection("discover", false)
	selection(selectionJSON(rev, "1"), false)
	t.Setenv("UDL_TEST_SC_MEMBERSHIP", `{"kind":"user","likes_count":4}`)
	// A liked set between tracks is unsupported even when the total matches.
	mixed := strings.Replace(listing.String(), `"webpage_url":"https://soundcloud.com/artist/3","ie_key":"Soundcloud"`, `"webpage_url":"https://soundcloud.com/artist/sets/mix","ie_key":"SoundcloudSet"`, 1)
	write("listing", mixed)
	selection("discover", false)
	selection(selectionJSON(rev, "1"), false)
	run()
	if entries, err := os.ReadDir(filepath.Join(root, "music")); err != nil || len(entries) != 0 {
		t.Fatal("mixed feed published media")
	}
	write("listing", listing.String())
	state := filepath.Join(root, "state/likes.scdl")
	release, busy, err := engine.TryLockSourceState(state)
	if err != nil || busy {
		t.Fatal(err)
	}
	run()
	release()
	if _, err := os.Stat(filepath.Join(root, "calls")); !os.IsNotExist(err) {
		t.Fatal("downloaded before verification")
	}
	{
		// Nothing above may prepare a record: discovery, full and refused runs,
		// and now a selection without the flag whose only transfer fails.
		first := discoveryRevision(t, selection("discover", true), engine.LikesSourceID, ids, []string{"new", "long", "new", "new"})
		selection("approve:"+selectionJSON(strings.Repeat("a", 64), "2"), false)
		selection("approve:"+selectionJSON(first, "2", "3"), false)
		selection(selectionJSON(first, "2"), true)
		owned, err := filepath.Glob(state + "*")
		if err != nil || !slices.Equal(owned, []string{state + ".lock"}) {
			t.Fatal("prepared a record without an approval", owned, err)
		}
		// The first approval stays usable when every transfer fails.
		selection("approve:"+selectionJSON(first, "2"), true)
		likes, err := engine.LoadVerifiedLikes(state, "https://soundcloud.com/listener/likes", filepath.Join(root, "music"))
		if err != nil || len(likes.Files) != 0 || read("state/likes.scdl") != "" {
			t.Fatal("no empty record for the first approval", likes, err)
		}
		saved, err := filepath.Glob(state + ".*.approval.json")
		if err != nil || len(saved) != 1 {
			t.Fatal(saved, err)
		}
		// The remaining checks start without a record.
		for _, path := range []string{saved[0], state, state + ".verified.json", filepath.Join(root, "calls"), filepath.Join(root, "approval-before-transfer")} {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	run("new", "skipped", "failed", "new")
	if read("calls") != "1\n2\n"+newest+"\n" {
		t.Fatal("wrong download order")
	}
	const folder = "music/soundcloud-likes/"
	if read(folder+"1.flac") != read("1.flac") || read(folder+newest+".mp3") != read(newest+".mp3") {
		t.Fatal("wrong destination")
	}
	snapshot := read("state/likes.scdl")
	record := read("state/likes.scdl.verified.json")
	checkOrder(newest, "1")
	write("listing", mixed)
	selection("discover", false)
	selection(selectionJSON(rev, "1"), false)
	run()
	if read("state/likes.scdl") != snapshot || read("state/likes.scdl.verified.json") != record || read("calls") != "1\n2\n"+newest+"\n" {
		t.Fatal("mixed feed changed publication")
	}
	write("listing", listing.String())
	if snapshot != "soundcloud 1 1.flac\nsoundcloud "+newest+" "+newest+".mp3\n" {
		t.Fatal("mixed run did not commit successful rows")
	}
	write("state/likes.scdl", snapshot+"soundcloud 2 orphan.m4a\n")
	run()
	write("state/likes.scdl", snapshot)

	write("config.yaml", strings.Replace(cfg, "/music", "/other", 1))
	run()
	if entries, err := os.ReadDir(filepath.Join(root, "other")); err != nil || len(entries) != 0 || read("state/likes.scdl") != snapshot || read("state/likes.scdl.verified.json") != record {
		t.Fatal("mismatched library changed files")
	}
	write("config.yaml", cfg)
	// Simulate exit after the final link and before its sync row was committed.
	partial := "soundcloud 1 1.flac\n"
	write("state/likes.scdl", partial)
	interrupted := discoveryRevision(t, selection("discover", true), engine.LikesSourceID, ids, []string{"new", "long", "new", "present"})
	approvals := func() []string {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(root, "state/*.approval.json"))
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	// Neither an ordinary selection nor a rejected one leaves an approval.
	selection("approve:"+selectionJSON(rev, "2"), false)
	selection("approve:"+selectionJSON(interrupted, "2", "3"), false)
	if found := approvals(); len(found) != 0 || read("calls") != "1\n2\n"+newest+"\n" {
		t.Fatal("unexpected approval", found)
	}
	selection("approve:"+selectionJSON(interrupted, "2"), true)
	saved := approvals()
	if len(saved) != 1 || read("approval-before-transfer") != saved[0]+"\n" {
		t.Fatal("approval was not saved before the failed transfer", saved)
	}
	approval, err := engine.ReadLikesApproval(saved[0])
	if err != nil || approval.URL != "https://soundcloud.com/listener/likes" || approval.Library != filepath.Join(root, "music") || approval.Revision != interrupted ||
		!slices.Equal(approval.Feed, ids) || !slices.Equal(approval.Tracks, []engine.ApprovedLike{{SoundCloudID: "2", Position: 3}}) {
		t.Fatalf("wrong approval %+v %v", approval, err)
	}
	if info, err := os.Lstat(saved[0]); err != nil || info.Mode() != 0o600 {
		t.Fatal("approval is not a private regular file", info, err)
	}
	event, transfer, _ := strings.Cut(progress.String(), "\n")
	if event != `{"digest":"`+approval.Digest+`","sourceId":"soundcloud-likes","type":"approval"}` {
		t.Fatal("wrong approval event", event)
	}
	progress.Reset()
	progress.WriteString(transfer)
	checkTransferEvents(t, progress.String(), engine.LikesSourceID, "soundcloudId", "2", "failed", 0)
	if read("state/likes.scdl") != partial || read("state/likes.scdl.verified.json") != record {
		t.Fatal("unselected intent changed")
	}
	recovered := selection(selectionJSON(interrupted, newest), true)
	checkTransferEvents(t, progress.String(), engine.LikesSourceID, "soundcloudId", newest, "present", 0)
	if !strings.Contains(recovered, `"outcome":"present"`) || read("state/likes.scdl") != snapshot || read("calls") != "1\n2\n"+newest+"\n2\n" {
		t.Fatal("selected recovery did not reuse linked audio", recovered)
	}
	checkOrder(newest, "1")
	write("state/likes.scdl", partial)
	write("retry", "")
	original := read("2.m4a")
	for _, bad := range []string{read(newest + ".mp3"), original[:len(original)-50]} {
		write("2.m4a", bad)
		run("present", "skipped", "failed", "present")
		if strings.Contains(read("state/likes.scdl"), "soundcloud 2 ") || strings.Contains(read("state/likes.scdl.verified.json"), "2.m4a") {
			t.Fatal("invalid M4A recorded")
		}
		if _, err := os.Stat(filepath.Join(root, folder, "2.m4a")); !os.IsNotExist(err) {
			t.Fatal("invalid M4A published")
		}
	}
	if read("state/likes.scdl") != snapshot {
		t.Fatal("missing row was not recovered")
	}
	write("2.m4a", original)
	write(folder+"2.m4a", "occupied")
	run("present", "skipped", "failed", "present")
	if read(folder+"2.m4a") != "occupied" || strings.Contains(read("state/likes.scdl.verified.json"), "2.m4a") {
		t.Fatal("overwritten or recorded conflicting destination")
	}
	if err := os.Remove(filepath.Join(root, folder+"2.m4a")); err != nil {
		t.Fatal(err)
	}
	selection(selectionJSON(rev, "2"), false)
	rev = discoveryRevision(t, selection("discover", true), engine.LikesSourceID, ids, []string{"present", "long", "new", "present"})
	selection(selectionJSON(rev, newest), false)
	selection("retry:"+selectionJSON(rev, "2"), false)
	retry := selection("retry:"+selectionJSON(rev, newest), true)
	if progress.Len() != 0 {
		t.Fatal("playback retry emitted progress", progress.String())
	}
	if !strings.Contains(retry, digests[newest]) || !strings.Contains(retry, `"playback":"unavailable"`) {
		t.Fatal(retry)
	}
	if read("state/likes.scdl.verified.json") != record {
		t.Fatal("playback retry modified verified record")
	}
	var chosen librarysync.Publication
	out := selection(selectionJSON(rev, "2"), true)
	checkTransferEvents(t, progress.String(), engine.LikesSourceID, "soundcloudId", "2", "success", len(original))
	if json.Unmarshal([]byte(out), &chosen) != nil || len(chosen.Tracks) != 1 || chosen.Tracks[0].SoundCloudID != "2" || chosen.Tracks[0].Position != 3 || chosen.Tracks[0].SHA256 != digests["2"] || chosen.Tracks[0].Outcome != "new" {
		t.Fatal(out)
	}
	checkOrder(newest, "2", "1")
	selection(selectionJSON(rev, "2"), false)
	if progress.String() != "discovery changed, fetch again\n" {
		t.Fatal("missing stale selection diagnostic", progress.String())
	}
	run("present", "skipped", "present", "present")
	checkOrder(newest, "2", "1")
	if read("calls") != "1\n2\n"+newest+"\n2\n2\n2\n2\n2\n" {
		t.Fatal("repeated download", read("calls"))
	}
	if read(folder+"2.m4a") != original {
		t.Fatal("original M4A bytes changed")
	}
	if entries, err := os.ReadDir(filepath.Join(root, folder)); err != nil || len(entries) != 3 {
		t.Fatal(entries, err)
	}
	// An interruption before installation can leave a verified intent
	// pointing at an occupied name. It must not block a different new Like.
	intent := read("state/likes.scdl.verified.json")
	lines := strings.Split(listing.String(), "\n")
	t.Setenv("UDL_TEST_SC_MEMBERSHIP", `{"kind":"user","likes_count":2}`)
	if err := os.Remove(filepath.Join(root, folder, "2.m4a")); err != nil {
		t.Fatal(err)
	}
	write("state/likes.scdl", snapshot)
	write("listing", lines[2]+"\n"+strings.ReplaceAll(lines[0], newest, "6")+"\n")
	write("6.mp3", read(newest+".mp3"))
	// Both IDs are selected. The older track must not take the filename
	// reserved by a newer interrupted publication.
	pending := strings.Replace(intent, "2.m4a", "6.mp3", 1)
	write("state/likes.scdl.verified.json", pending)
	write(folder+"2.m4a", "occupied")
	rev = discoveryRevision(t, selection("discover", true), engine.LikesSourceID, []string{"2", "6"}, []string{"new", "new"})
	selection(selectionJSON(rev, "2", "6"), true)
	if _, err := os.Stat(filepath.Join(root, folder, "6.mp3")); !os.IsNotExist(err) {
		t.Error("another selected track took a pending name")
	}
	if read("state/likes.scdl.verified.json") != pending || read("state/likes.scdl") != snapshot {
		t.Error("failed retry discarded previous intent")
	}
	if err := os.Remove(filepath.Join(root, folder, "2.m4a")); err != nil {
		t.Fatal(err)
	}
	// Reverse the order. The owner now commits a replacement first,
	// releasing the old name for the other selected track.
	write("listing", strings.ReplaceAll(lines[0], newest, "6")+"\n"+lines[2]+"\n")
	rev = discoveryRevision(t, selection("discover", true), engine.LikesSourceID, []string{"6", "2"}, []string{"new", "new"})
	if strings.Count(selection(selectionJSON(rev, "2", "6"), true), `"outcome":"new"`) != 2 {
		t.Fatal("committed replacement retained the old name")
	}
	checkOrder("6", "2", newest, "1")
	if err := os.Remove(filepath.Join(root, folder, "2.m4a")); err != nil {
		t.Fatal(err)
	}
	for i, occupied := range []string{"2.m4a", "2.M4A"} {
		write("state/likes.scdl", snapshot)
		write("state/likes.scdl.verified.json", intent)
		write(folder+occupied, "different bytes")
		id := fmt.Sprint(i + 4)
		ids = []string{id, "2"}
		write(id+".mp3", read(newest+".mp3"))
		digests[id] = digests[newest]
		write("listing", strings.ReplaceAll(lines[0], newest, id)+"\n"+lines[2]+"\n")
		run("new", "failed")
		if read(folder+occupied) != "different bytes" || read(folder+id+".mp3") != read(id+".mp3") || strings.Contains(read("state/likes.scdl"), "soundcloud 2 ") {
			t.Fatal("conflicting intent blocked unrelated publication")
		}
		checkOrder(id, newest, "1")
		if err := os.Remove(filepath.Join(root, folder, occupied)); err != nil {
			t.Fatal(err)
		}
	}
	// An identical unrecorded destination still requires a verified transfer.
	t.Setenv("UDL_TEST_SC_MEMBERSHIP", `{"kind":"user","likes_count":1}`)
	write("listing", strings.ReplaceAll(lines[0], newest, "7")+"\n")
	audio := read(newest + ".mp3")
	write("7.mp3", audio)
	write(folder+"7.mp3", audio)
	rev = discoveryRevision(t, selection("discover", true), engine.LikesSourceID, []string{"7"}, []string{"new"})
	if !strings.Contains(selection(selectionJSON(rev, "7"), true), `"outcome":"present"`) {
		t.Fatal("identical destination was not reused")
	}
	checkTransferEvents(t, progress.String(), engine.LikesSourceID, "soundcloudId", "7", "success", len(audio))
	checkOrder("7", "5", newest, "1")
	ids = []string{newest}
	write("listing", lines[0]+"\n")
	t.Setenv("UDL_TEST_SC_MEMBERSHIP", `{"kind":"user","likes_count":1}`)
	run("present")
	checkOrder(newest, "7", "5", "1")
	if read(folder+"1.flac") != read("1.flac") {
		t.Fatal("removed older Like")
	}
	// Legacy records without order stay untouched on discovery and retry-playback,
	// and never infer order for unobserved tracks absent from the feed.
	var legacy map[string]json.RawMessage
	if err := json.Unmarshal([]byte(read("state/likes.scdl.verified.json")), &legacy); err != nil {
		t.Fatal(err)
	}
	delete(legacy, "order")
	legacyBytes, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	write("state/likes.scdl.verified.json", string(legacyBytes))
	rev = discoveryRevision(t, selection("discover", true), engine.LikesSourceID, ids, []string{"present"})
	if read("state/likes.scdl.verified.json") != string(legacyBytes) {
		t.Fatal("discover modified legacy verified record")
	}
	selection("retry:"+selectionJSON(rev, newest), true)
	if read("state/likes.scdl.verified.json") != string(legacyBytes) {
		t.Fatal("retry-playback modified legacy verified record")
	}
	run("present")
	checkOrder(newest)
	// Invalid full-feed URL leaves pending recovery/cleanup state untouched on disk.
	fullState := read("state/likes.scdl")
	withoutNewest := strings.Replace(fullState, "soundcloud "+newest+" "+newest+".mp3\n", "", 1)
	if withoutNewest == fullState {
		t.Fatal("missing newest row in state")
	}
	var intentRecord struct {
		Files map[string]json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal([]byte(intent), &intentRecord); err != nil {
		t.Fatal(err)
	}
	var legacyFiles map[string]json.RawMessage
	if err := json.Unmarshal(legacy["files"], &legacyFiles); err != nil {
		t.Fatal(err)
	}
	legacyFiles["2"] = intentRecord.Files["2"]
	legacyWithMissingBytes, err := json.Marshal(legacyFiles)
	if err != nil {
		t.Fatal(err)
	}
	legacyWithMissing := map[string]json.RawMessage{
		"url":     legacy["url"],
		"library": legacy["library"],
		"files":   legacyWithMissingBytes,
	}
	legacyWithMissingJSON, err := json.Marshal(legacyWithMissing)
	if err != nil {
		t.Fatal(err)
	}
	write("state/likes.scdl", withoutNewest)
	write("state/likes.scdl.verified.json", string(legacyWithMissingJSON))
	callsBefore := read("calls")
	write("listing", strings.Replace(lines[0], "https://soundcloud.com/artist/"+newest, "https://soundcloud.com/artist/sets/mix", 1)+"\n")
	run()
	if read("state/likes.scdl") != withoutNewest || read("state/likes.scdl.verified.json") != string(legacyWithMissingJSON) || read("calls") != callsBefore {
		t.Fatal("invalid full-feed URL modified state or record")
	}
	write("listing", lines[0]+"\n")
	// Legacy no-order pending intent recovery persists durable order on selected and full runs.
	recoveredState := withoutNewest + "soundcloud " + newest + " " + newest + ".mp3\n"
	write("state/likes.scdl.verified.json", string(legacyBytes))
	rev = discoveryRevision(t, selection("discover", true), engine.LikesSourceID, ids, []string{"new"})
	if !strings.Contains(selection(selectionJSON(rev, newest), true), `"outcome":"present"`) {
		t.Fatal("selected recovery of legacy intent failed")
	}
	if read("state/likes.scdl") != recoveredState || read("calls") != callsBefore {
		t.Fatal("selected recovery of legacy intent did not commit without redownload")
	}
	checkOrder(newest)
	write("state/likes.scdl", withoutNewest)
	write("state/likes.scdl.verified.json", string(legacyBytes))
	run("present")
	if read("state/likes.scdl") != recoveredState || read("calls") != callsBefore {
		t.Fatal("full recovery of legacy intent did not commit without redownload")
	}
	checkOrder(newest)
	// Full publication flushes pruned missing intents to disk even when nothing publishes,
	// both when order is unchanged and for legacy no-order records.
	orderedWithMissing := map[string]json.RawMessage{
		"url":     legacy["url"],
		"library": legacy["library"],
		"order":   json.RawMessage(`["2","` + newest + `"]`),
		"files":   legacyWithMissingBytes,
	}
	orderedWithMissingJSON, err := json.Marshal(orderedWithMissing)
	if err != nil {
		t.Fatal(err)
	}
	write("state/likes.scdl.verified.json", string(orderedWithMissingJSON))
	run("present")
	if strings.Contains(read("state/likes.scdl.verified.json"), "2.m4a") {
		t.Fatal("full run did not persist pruned ordered intent")
	}
	checkOrder(newest)
	write("state/likes.scdl.verified.json", string(legacyWithMissingJSON))
	ids = []string{"3"}
	write("listing", lines[1]+"\n")
	run("skipped")
	if cleanedRecord := read("state/likes.scdl.verified.json"); strings.Contains(cleanedRecord, "2.m4a") || strings.Contains(cleanedRecord, `"order"`) {
		t.Fatalf("full run did not persist pruned legacy intent cleanly: %s", cleanedRecord)
	}
	ids = []string{newest}
	write("listing", lines[0]+"\n")
	// Reject malformed order in verified record.
	legacy["order"] = json.RawMessage(`null`)
	malformedBytes, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	write("state/likes.scdl.verified.json", string(malformedBytes))
	selection("discover", false)
	run()
	// Restore valid record for final tampered-bytes checks.
	delete(legacy, "order")
	legacyBytes, _ = json.Marshal(legacy)
	write("state/likes.scdl.verified.json", string(legacyBytes))
	rev = discoveryRevision(t, selection("discover", true), engine.LikesSourceID, ids, []string{"present"})
	write(folder+newest+".mp3", "changed")
	selection("retry:"+selectionJSON(rev, newest), false)
	run("failed")
}
