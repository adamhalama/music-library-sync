package recentlikes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
)

const (
	profile = "https://soundcloud.com/example-listener"
	media   = "https://cf-media.sndcdn.com/original?signature=private"
)

type fixture struct {
	t        *testing.T
	root     string
	cfg      settings
	likes    []like
	resolved *track // Overrides the independent lookup of the candidate.
	link     string
	audio    []byte
	respond  func(*http.Request) *http.Response
	requests []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	no := false
	f := &fixture{t: t, root: root, link: media, cfg: settings{
		Version: 1, ProfileURL: profile, UserID: "4242", CutoffTrackID: "905", HoldingDir: filepath.Join(root, "holding"),
		History: historySettings{StateFile: filepath.Join(root, "state", "likes.scdl"), VerifiedRecord: &no,
			ApprovalFiles: []string{}, LibraryRoots: []string{filepath.Join(root, "library")}},
	}}
	for _, dir := range []string{"holding", "state", "library"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.write("state/likes.scdl", "soundcloud 908 Known.mp3\nsoundcloud 700\n")
	f.write("library/Known.mp3", "x")
	f.likes = []like{f.like(909, "Newest", 200000), f.like(908, "Known", 200000), f.like(907, "Tone", 3000), f.like(906, "Mix", 1200001), f.like(905, "Cutoff", 200000), f.like(904, "Older", 200000)}
	f.likes[0].Track.Downloadable = false
	f.retime()
	return f
}

func (f *fixture) like(id uint64, title string, ms int64) like {
	t := &track{Kind: "track", ID: id, Title: title, Duration: ms, Permalink: fmt.Sprintf("https://soundcloud.com/example-artist/track-%d", id), Downloadable: true, HasDownloadsLeft: true}
	t.User.Username = "Example Artist"
	return like{Kind: "like", Track: t}
}

func (f *fixture) retime() {
	for i := range f.likes {
		f.likes[i].CreatedAt = time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
	}
}

func (f *fixture) write(name, text string) string {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *fixture) RoundTrip(r *http.Request) (*http.Response, error) {
	if len(r.Cookies()) != 0 || r.Header.Get("Authorization") != "" || r.Method != http.MethodGet {
		f.t.Errorf("unexpected credentials or method in %s", r.URL)
	}
	f.requests = append(f.requests, r.URL.Host+r.URL.Path)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if f.respond != nil {
		if resp := f.respond(r); resp != nil {
			return resp, nil
		}
	}
	reply := func(v any) *http.Response {
		data, err := json.Marshal(v)
		if err != nil {
			f.t.Fatal(err)
		}
		return response(200, data)
	}
	q := r.URL.Query()
	switch r.URL.Host + r.URL.Path {
	case "soundcloud.com/discover":
		return response(200, []byte(`<script>window.__sc_hydration = [{"hydratable":"apiClient","data":{"id":"guest"}}];</script>`)), nil
	case "api-v2.soundcloud.com/resolve":
		if q.Get("url") == profile {
			return reply(map[string]any{"kind": "user", "id": 4242, "permalink_url": profile}), nil
		}
		if f.resolved != nil {
			return reply(f.resolved), nil
		}
		for _, l := range f.likes {
			if l.Track != nil && l.Track.Permalink == q.Get("url") {
				return reply(l.Track), nil
			}
		}
	case "api-v2.soundcloud.com/users/4242/likes":
		if q.Get("limit") != "100" || q.Get("linked_partitioning") != "1" || q.Get("offset") != "0" || q.Get("client_id") != "guest" {
			f.t.Errorf("unexpected Likes query %s", r.URL.RawQuery)
		}
		return reply(map[string]any{"collection": f.likes, "next_href": "https://api-v2.soundcloud.com/more"}), nil
	case "api-v2.soundcloud.com/tracks/907/download":
		return reply(map[string]any{"redirectUri": f.link}), nil
	case "cf-media.sndcdn.com/original":
		return response(200, f.audio), nil
	}
	return response(404, nil), nil
}

func response(status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, ContentLength: int64(len(body)), Body: io.NopCloser(bytes.NewReader(body))}
}

func (f *fixture) config() string {
	f.t.Helper()
	data, err := json.Marshal(f.cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.write("config.json", string(data))
}

func (f *fixture) run(ctx context.Context, in string, command ...string) (stdout, stderr string, code int) {
	f.t.Helper()
	var out, errOut bytes.Buffer
	args := append([]string{"--config", f.config(), "library"}, command...)
	code = report(ctx, run(ctx, args, strings.NewReader(in), &out, &errOut, f), &errOut)
	return out.String(), errOut.String(), code
}

func (f *fixture) discover() (rows []row, revision string) {
	f.t.Helper()
	out, errOut, code := f.run(context.Background(), "", "discover", "soundcloud-likes", "--recent-one")
	if code != 0 {
		f.t.Fatalf("discover: %s", errOut)
	}
	return parseListing(f.t, out)
}

func parseListing(t *testing.T, out string) (rows []row, revision string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	for i, line := range lines {
		var event struct {
			row
			Count    int    `json:"count"`
			Revision string `json:"revision"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if i < len(lines)-1 {
			if event.Type != "row" || event.Position != i+1 || event.Source != "soundcloud-likes" {
				t.Fatalf("unexpected row %s", line)
			}
			rows = append(rows, event.row)
		} else if event.Type != "complete" || event.Count != len(rows) || !revisionPattern.MatchString(event.Revision) {
			t.Fatalf("unexpected completion %s", line)
		}
		revision = event.Revision
	}
	return rows, revision
}

func selection(revision, id string) string {
	return fmt.Sprintf(`{"revision":%q,"ids":[%q]}`, revision, id)
}

func (f *fixture) publish(revision, id string) (stdout, stderr string, code int) {
	f.t.Helper()
	return f.run(context.Background(), selection(revision, id), "publish", "soundcloud-likes", "--selection-stdin", "--recent-one")
}

func (f *fixture) transfers() (n int) {
	for _, r := range f.requests {
		if strings.Contains(r, "sndcdn.com") {
			n++
		}
	}
	return n
}

func (f *fixture) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(f.root, name))
	return err == nil
}

func (f *fixture) audioFile(ext, seconds string, args ...string) []byte {
	f.t.Helper()
	path := filepath.Join(f.t.TempDir(), "tone"+ext)
	args = append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=duration=" + seconds}, append(args, path)...)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		f.t.Skipf("ffmpeg cannot generate %s: %v %s", ext, err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return data
}

// normal returns the bytes of everything the tool must never change.
func (f *fixture) normal() string {
	f.t.Helper()
	var b strings.Builder
	for _, dir := range []string{"state", "library"} {
		err := filepath.WalkDir(filepath.Join(f.root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(path, ".scdl.lock") {
				return err
			}
			data, err := os.ReadFile(path)
			fmt.Fprintf(&b, "%s %x\n", path, data)
			return err
		})
		if err != nil {
			f.t.Fatal(err)
		}
	}
	return b.String()
}

func statuses(rows []row) string {
	var parts []string
	for _, r := range rows {
		parts = append(parts, r.ID+":"+r.Status)
	}
	return strings.Join(parts, " ")
}

func TestDiscoverListsOnlyVisibleTracks(t *testing.T) {
	f := newFixture(t)
	var playlist like
	if err := json.Unmarshal([]byte(`{"kind":"like","playlist":{"kind":"playlist","id":1}}`), &playlist); err != nil {
		t.Fatal(err)
	}
	f.likes = append([]like{playlist}, f.likes...)
	f.retime()
	before := f.normal()
	rows, revision := f.discover()
	if got := statuses(rows); got != "909:unknown 907:new 906:long" {
		t.Fatalf("rows = %s", got)
	}
	if rows[1].Title != "Tone" || rows[1].Artist != "Example Artist" || rows[1].Duration != 3000 {
		t.Fatalf("row = %+v", rows[1])
	}
	if _, again := f.discover(); again != revision {
		t.Fatal("an unchanged listing has a new revision")
	}
	// The visible rows stay the same, but every real position moves.
	f.likes = f.likes[1:]
	f.retime()
	if rows, again := f.discover(); again == revision || statuses(rows) != "909:unknown 907:new 906:long" {
		t.Fatal("the revision does not cover real positions")
	}
	if f.normal() != before || f.transfers() != 0 {
		t.Fatal("discovery changed normal files or transferred audio")
	}
}

func TestEligibility(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*track)
		want string
	}{
		"exact limit":       {func(t *track) { t.Duration = 1200000 }, "new"},
		"over limit":        {func(t *track) { t.Duration = 1200001 }, "long"},
		"no duration":       {func(t *track) { t.Duration = 0 }, "unknown"},
		"negative duration": {func(t *track) { t.Duration = -5 }, "unknown"},
		"stream only":       {func(t *track) { t.Downloadable = false }, "unknown"},
		"no downloads left": {func(t *track) { t.HasDownloadsLeft = false }, "unknown"},
		"preview only":      {func(t *track) { t.Policy = "SNIP" }, "unknown"},
		"blocked":           {func(t *track) { t.Policy = "BLOCK" }, "unknown"},
		"rounded down":      {func(t *track) { t.FullDuration = "2953" }, "new"},
		"rounded up":        {func(t *track) { t.FullDuration = "3005" }, "new"},
		"shorter by 1 s":    {func(t *track) { t.FullDuration = "2000" }, "new"},
		"longer by 1 s":     {func(t *track) { t.FullDuration = "4000" }, "new"},
		"too short":         {func(t *track) { t.FullDuration = "1999" }, "unknown"},
		"shortened":         {func(t *track) { t.FullDuration = "4001" }, "unknown"},
		"zero full length":  {func(t *track) { t.Duration, t.FullDuration = 500, "0" }, "unknown"},
		"negative full":     {func(t *track) { t.Duration, t.FullDuration = 500, "-1" }, "unknown"},
		"fractional full":   {func(t *track) { t.FullDuration = "3000.5" }, "unknown"},
		"full at limit":     {func(t *track) { t.Duration, t.FullDuration = 1199990, "1200000" }, "new"},
		"full over limit":   {func(t *track) { t.Duration, t.FullDuration = 1200000, "1200001" }, "long"},
		"rounded preview":   {func(t *track) { t.FullDuration, t.Policy = "3005", "SNIP" }, "unknown"},
		"rounded blocked":   {func(t *track) { t.FullDuration, t.Policy = "3005", "BLOCK" }, "unknown"},
		"private":           {func(t *track) { t.Sharing = "private" }, "unknown"},
		"no title":          {func(t *track) { t.Title = " / " }, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			tc.edit(f.likes[2].Track)
			rows, _ := f.discover()
			if rows[1].ID != "907" || rows[1].Status != tc.want || rows[1].Duration < 0 {
				t.Fatalf("row = %+v, want %s", rows[1], tc.want)
			}
		})
	}
}

func TestDiscoverRefusesAnUncertainPage(t *testing.T) {
	for name, edit := range map[string]func(*fixture){
		"missing cutoff":  func(f *fixture) { f.cfg.CutoffTrackID = "123" },
		"repeated cutoff": func(f *fixture) { f.likes = append(f.likes, f.like(905, "Cutoff", 1)); f.retime() },
		"repeated track":  func(f *fixture) { f.likes = append(f.likes, f.like(907, "Tone", 3000)); f.retime() },
		"wrong order": func(f *fixture) {
			f.likes[1].CreatedAt, f.likes[2].CreatedAt = f.likes[2].CreatedAt, f.likes[1].CreatedAt
		},
		"tied cutoff":      func(f *fixture) { f.likes[4].CreatedAt = f.likes[3].CreatedAt },
		"no date":          func(f *fixture) { f.likes[0].CreatedAt = "" },
		"unknown outer":    func(f *fixture) { f.likes[0].Kind = "repost" },
		"unknown inner":    func(f *fixture) { f.likes[0].Track.Kind = "episode" },
		"no target":        func(f *fixture) { f.likes[0].Track = nil },
		"unsafe permalink": func(f *fixture) { f.likes[0].Track.Permalink = "https://example.com/a/b" },
		"no ID":            func(f *fixture) { f.likes[0].Track.ID = 0 },
		"other profile":    func(f *fixture) { f.cfg.ProfileURL = "https://soundcloud.com/someone-else" },
		"too many": func(f *fixture) {
			for id := uint64(1); id <= 100; id++ {
				f.likes = append(f.likes, f.like(id, "x", 1))
			}
			f.retime()
		},
		"redirect": func(f *fixture) {
			f.respond = func(r *http.Request) *http.Response {
				if strings.HasSuffix(r.URL.Path, "/likes") {
					resp := response(302, nil)
					resp.Header.Set("Location", "https://api-v2.soundcloud.com/elsewhere")
					return resp
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			edit(f)
			out, errOut, code := f.run(context.Background(), "", "discover", "soundcloud-likes", "--recent-one")
			if code == 0 || out != "" || errOut == "" {
				t.Fatalf("code %d, output %q, error %q", code, out, errOut)
			}
			t.Log(errOut)
			if strings.Contains(strings.Join(f.requests, " "), "elsewhere") {
				t.Fatal("followed a redirect")
			}
		})
	}
}

func TestPageOfNinetyNineIsEnough(t *testing.T) {
	f := newFixture(t)
	for id := uint64(1); len(f.likes) < 99; id++ {
		f.likes = append(f.likes, f.like(id, "x", 1000))
	}
	f.retime()
	if rows, _ := f.discover(); len(rows) != 3 {
		t.Fatalf("got %d rows", len(rows))
	}
}

func approval(t *testing.T, url string, id string) string {
	t.Helper()
	a := engine.LikesApproval{Version: 1, SourceID: "soundcloud-likes", URL: url, Library: "/srv/music", Revision: strings.Repeat("a", 64),
		Feed: []string{"909", id}, Tracks: []engine.ApprovedLike{{SoundCloudID: id, Position: 2}}}
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	a.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
	if data, err = json.Marshal(a); err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestHistoryExcludesOrBlocksTheCandidate(t *testing.T) {
	verified := func(url string) string {
		return fmt.Sprintf(`{"url":%q,"library":"/srv/music","files":{"907":{"path":"Tone.mp3","sha256":"%s","size":1,"isrc":""}}}`, url, strings.Repeat("a", 64))
	}
	const hidden, blocked = "909:unknown 906:long", "909:unknown 907:unknown 906:long"
	for name, tc := range map[string]struct {
		edit func(*fixture)
		want string // Empty means that discovery fails.
	}{
		"state row without a path": {func(f *fixture) { f.write("state/likes.scdl", "soundcloud 908 Known.mp3\nsoundcloud 907\n") }, hidden},
		"archive": {func(f *fixture) {
			f.cfg.History.ArchiveFile = f.write("state/archive.txt", "soundcloud 907\nyoutube abc\n")
		}, hidden},
		"pending record":        {func(f *fixture) { f.write("state/likes.scdl.verified.json", verified(profile+"/likes")) }, hidden},
		"approval beside state": {func(f *fixture) { f.write("state/likes.scdl.x.approval.json", approval(f.t, profile+"/likes", "907")) }, hidden},
		"approval elsewhere": {func(f *fixture) {
			f.cfg.History.ApprovalFiles = []string{f.write("approved.json", approval(f.t, profile+"/likes", "907"))}
			f.cfg.HoldingDir = moveHolding(f)
		}, hidden},
		"same title in library":  {func(f *fixture) { f.write("library/tone.FLAC", "x") }, blocked},
		"artist and title":       {func(f *fixture) { f.write("library/Example Artist - Tone.mp3", "x") }, blocked},
		"provider ID in library": {func(f *fixture) { f.write("library/Renamed [907].mp3", "x") }, blocked},

		"missing state":   {func(f *fixture) { f.cfg.History.StateFile = filepath.Join(f.root, "state", "gone.scdl") }, ""},
		"empty state":     {func(f *fixture) { f.write("state/likes.scdl", "") }, ""},
		"partial state":   {func(f *fixture) { f.write("state/likes.scdl", "soundcloud 908 Known.mp3\nsoundcloud 90") }, ""},
		"damaged state":   {func(f *fixture) { f.write("state/likes.scdl", "soundcloud 908 Known.mp3\nKnown.mp3\n") }, ""},
		"invalid ID":      {func(f *fixture) { f.write("state/likes.scdl", "soundcloud abc Known.mp3\n") }, ""},
		"missing archive": {func(f *fixture) { f.cfg.History.ArchiveFile = filepath.Join(f.root, "state", "gone.txt") }, ""},
		"missing record":  {func(f *fixture) { yes := true; f.cfg.History.VerifiedRecord = &yes }, ""},
		"damaged record":  {func(f *fixture) { f.write("state/likes.scdl.verified.json", `{"files":`) }, ""},
		"foreign record": {func(f *fixture) {
			f.write("state/likes.scdl.verified.json", verified("https://soundcloud.com/other/likes"))
		}, ""},
		"damaged approval": {func(f *fixture) {
			f.write("state/likes.scdl.x.approval.json", strings.Replace(approval(f.t, profile+"/likes", "907"), "907", "906", 1))
		}, ""},
		"unavailable library": {func(f *fixture) { _ = os.Remove(filepath.Join(f.root, "library/Known.mp3")) }, ""},
		"unfinished download": {func(f *fixture) { _ = os.Mkdir(filepath.Join(f.root, "library/.udl-stage-likes-1"), 0o700) }, ""},
		"linked state": {func(f *fixture) {
			link := filepath.Join(f.root, "state", "link.scdl")
			_ = os.Symlink(f.cfg.History.StateFile, link)
			f.cfg.History.StateFile = link
		}, ""},
		"linked folder outside": {func(f *fixture) {
			_ = os.Symlink(filepath.Join(f.root, "state"), filepath.Join(f.root, "library/more"))
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			tc.edit(f)
			out, errOut, code := f.run(context.Background(), "", "discover", "soundcloud-likes", "--recent-one")
			if tc.want == "" {
				if code == 0 || out != "" || len(f.requests) != 0 {
					t.Fatalf("code %d, output %q, requests %v", code, out, f.requests)
				}
				t.Log(errOut)
				return
			}
			if code != 0 {
				t.Fatal(errOut)
			}
			rows, revision := parseListing(t, out)
			if got := statuses(rows); got != tc.want {
				t.Fatalf("rows = %s, want %s", got, tc.want)
			}
			if _, _, code := f.publish(revision, "907"); code == 0 || f.transfers() != 0 || f.exists("holding/claim.json") {
				t.Fatal("an ineligible track was accepted")
			}
		})
	}
}

// An approval in the test root would otherwise contain the holding directory.
func moveHolding(f *fixture) string {
	dir := f.t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

func TestPublishSavesRealAudioOnce(t *testing.T) {
	for _, tc := range []struct {
		ext  string
		args []string
	}{{".wav", nil}, {".flac", nil}, {".aiff", nil}, {".mp3", nil}, {".m4a", []string{"-c:a", "aac"}}} {
		t.Run(tc.ext, func(t *testing.T) {
			f := newFixture(t)
			f.audio = f.audioFile(tc.ext, "3", tc.args...)
			f.likes[2].Track.FullDuration = "2953"
			before := f.normal()
			_, revision := f.discover()
			out, errOut, code := f.publish(revision, "907")
			if code != 0 {
				t.Fatal(errOut)
			}
			sum := fmt.Sprintf("%x", sha256.Sum256(f.audio))
			want := `{"sourceId":"soundcloud-likes","tracks":[{"soundcloudId":"907","position":2,"title":"Tone","artist":"Example Artist","outcome":"new","publication":"published","playback":"unavailable","sha256":"` + sum + `"}]}` + "\n"
			if out != want {
				t.Fatalf("got  %s\nwant %s", out, want)
			}
			saved, err := os.ReadFile(filepath.Join(f.root, "holding", "soundcloud-907"+tc.ext))
			if err != nil || !bytes.Equal(saved, f.audio) {
				t.Fatalf("saved file: %v", err)
			}
			for _, phase := range []string{`"phase":"starting"`, `"phase":"downloading","bytes":`, fmt.Sprintf(`"phase":"finished","outcome":"success","bytes":%d,"totalBytes":%d`, len(saved), len(saved))} {
				if !strings.Contains(errOut, phase) {
					t.Errorf("progress lacks %s in %s", phase, errOut)
				}
			}
			if f.normal() != before || f.exists("holding/transfer.part") {
				t.Fatal("publication changed normal files or left a partial file")
			}
			if strings.Contains(errOut, "signature") {
				t.Fatal("output contains the signed address")
			}

			// The same holding directory never permits another transfer.
			f.requests = nil
			if _, _, code := f.publish(revision, "907"); code == 0 || len(f.requests) != 0 {
				t.Fatal("replay was not refused before the first request")
			}
			if rows, _ := f.discover(); statuses(rows) != "909:unknown 907:unknown 906:long" {
				t.Fatalf("rows after use = %s", statuses(rows))
			}
		})
	}
}

func TestPublishRefusesStaleOrIneligibleSelection(t *testing.T) {
	for name, tc := range map[string]struct {
		id   string
		edit func(*fixture)
	}{
		"new Like":        {"907", func(f *fixture) { f.likes = append([]like{f.like(910, "Newer", 1000)}, f.likes...); f.retime() }},
		"changed older":   {"907", func(f *fixture) { f.likes[5].Track.Title = "Renamed" }},
		"history grew":    {"907", func(f *fixture) { f.write("state/likes.scdl", "soundcloud 908 Known.mp3\nsoundcloud 1 One.mp3\n") }},
		"changed config":  {"907", func(f *fixture) { f.cfg.CutoffTrackID = "904" }},
		"changed track":   {"907", func(f *fixture) { c := *f.likes[2].Track; c.ID = 1907; f.resolved = &c }},
		"changed address": {"907", func(f *fixture) { c := *f.likes[2].Track; c.Permalink += "-2"; f.resolved = &c }},
		"withdrawn":       {"907", func(f *fixture) { c := *f.likes[2].Track; c.Downloadable = false; f.resolved = &c }},
		"stream only":     {"909", func(*fixture) {}},
		"long":            {"906", func(*fixture) {}},
		"downloaded":      {"908", func(*fixture) {}},
		"cutoff":          {"905", func(*fixture) {}},
		"older":           {"904", func(*fixture) {}},
		"unlisted":        {"1", func(*fixture) {}},
		"history changes during lookup": {"907", func(f *fixture) {
			f.respond = func(r *http.Request) *http.Response {
				if strings.Contains(r.URL.RawQuery, "track-907") {
					f.write("state/likes.scdl", "soundcloud 908 Known.mp3\nsoundcloud 907 Tone.mp3\n")
				}
				return nil
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			_, revision := f.discover()
			tc.edit(f)
			out, _, code := f.publish(revision, tc.id)
			if code == 0 || out != "" || f.transfers() != 0 || f.exists("holding/claim.json") {
				t.Fatalf("code %d, output %q, requests %v", code, out, f.requests)
			}
			if strings.Contains(strings.Join(f.requests, " "), "/download") {
				t.Fatal("requested a download")
			}
		})
	}
}

func TestRefusedAddressKeepsTheTransferAvailable(t *testing.T) {
	// Rejected addresses must reach the provider check without decoding audio.
	// Satisfy the executable lookup even on hosts without FFmpeg installed.
	bin := t.TempDir()
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)

	for name, link := range map[string]string{
		"insecure": "http://cf-media.sndcdn.com/original", "other host": "https://example.com/original",
		"lookalike": "https://evilsndcdn.com/original", "suffix": "https://cf-media.sndcdn.com.example.com/original",
		"port": "https://cf-media.sndcdn.com:8443/original", "login": "https://a:b@cf-media.sndcdn.com/original",
		"stream": "https://cf-hls-media.sndcdn.com/playlist.m3u8?x=1", "empty": "", "file": "file:///etc/passwd",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.link = link
			_, revision := f.discover()
			_, errOut, code := f.publish(revision, "907")
			if code == 0 || !strings.Contains(errOut, "unexpected download address") || f.transfers() != 0 || f.exists("holding/claim.json") {
				t.Fatalf("code %d, error %s, requests %v", code, errOut, f.requests)
			}
		})
	}
	t.Run("guests refused", func(t *testing.T) {
		f := newFixture(t)
		f.respond = func(r *http.Request) *http.Response {
			if strings.HasSuffix(r.URL.Path, "/download") {
				return response(401, nil)
			}
			return nil
		}
		_, revision := f.discover()
		if _, errOut, code := f.publish(revision, "907"); code == 0 || !strings.Contains(errOut, "guests") || f.exists("holding/claim.json") {
			t.Fatalf("code %d, error %s", code, errOut)
		}
	})
}

type brokenBody struct {
	io.Reader
	fail func() error
}

func (b brokenBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = b.fail()
	}
	return n, err
}
func (brokenBody) Close() error { return nil }

func TestFailedTransferIsNeverRepeated(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := func(edit func(*http.Response, []byte)) func(*fixture) {
		return func(f *fixture) {
			f.respond = func(r *http.Request) *http.Response {
				if r.URL.Host != "cf-media.sndcdn.com" {
					return nil
				}
				resp := response(200, f.audio)
				edit(resp, f.audio)
				return resp
			}
		}
	}
	for name, edit := range map[string]func(*fixture){
		"redirect": body(func(r *http.Response, _ []byte) {
			r.StatusCode = 302
			r.Header.Set("Location", "https://example.com/original")
		}),
		"expired":      body(func(r *http.Response, _ []byte) { r.StatusCode = 403 }),
		"unknown size": body(func(r *http.Response, _ []byte) { r.ContentLength = -1 }),
		"truncated":    body(func(r *http.Response, _ []byte) { r.ContentLength++ }),
		"oversized":    body(func(r *http.Response, _ []byte) { r.ContentLength-- }),
		"disconnected": body(func(r *http.Response, a []byte) {
			r.Body = brokenBody{bytes.NewReader(a[:len(a)/2]), func() error { return errors.New("reset") }}
		}),
		"interrupted": body(func(r *http.Response, a []byte) {
			r.Body = brokenBody{bytes.NewReader(a[:len(a)/2]), func() error { cancel(); return context.Canceled }}
		}),
		"not audio":    func(f *fixture) { f.audio = []byte("<html>Sorry</html>") },
		"wrong length": func(f *fixture) { f.audio = f.audioFile(".wav", "9") },
		"half a file":  func(f *fixture) { f.audio = f.audio[:len(f.audio)/10] },
		"occupied":     body(func(_ *http.Response, _ []byte) {}),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.audio = f.audioFile(".wav", "3")
			f.likes[2].Track.Duration = 3000
			if name == "half a file" {
				f.audio = f.audioFile(".wav", "8")
				f.likes[2].Track.Duration = 8000
			}
			edit(f)
			if name == "occupied" {
				respond := f.respond
				f.respond = func(r *http.Request) *http.Response {
					if r.URL.Host == "cf-media.sndcdn.com" {
						f.write("holding/soundcloud-907.wav", "someone else's file")
					}
					return respond(r)
				}
			}
			_, revision := f.discover()
			use := context.Background()
			if name == "interrupted" {
				use = ctx
			}
			out, errOut, code := f.run(use, selection(revision, "907"), "publish", "soundcloud-likes", "--selection-stdin", "--recent-one")
			if code == 0 || out != "" || !strings.Contains(errOut, `"outcome":"failed"`) || strings.Contains(errOut, "signature") {
				t.Fatalf("code %d, output %q, error %s", code, out, errOut)
			}
			t.Log(errOut)
			if name == "interrupted" && code != exitcode.Interrupted {
				t.Fatalf("code %d", code)
			}
			if name == "occupied" {
				if data, _ := os.ReadFile(filepath.Join(f.root, "holding/soundcloud-907.wav")); string(data) != "someone else's file" {
					t.Fatal("an existing file was replaced")
				}
			} else if f.exists("holding/soundcloud-907.wav") {
				t.Fatal("an unverified file was saved")
			}
			if !f.exists("holding/claim.json") || f.exists("holding/receipt.json") || f.transfers() != 1 {
				t.Fatal("the attempt was not recorded exactly once")
			}
			f.respond, f.audio = nil, f.audioFile(".wav", "3")
			if rows, _ := f.discover(); strings.Contains(statuses(rows), "new") {
				t.Fatal("a used holding directory still offers a track")
			}
			if _, _, code := f.publish(revision, "907"); code == 0 || f.transfers() != 1 {
				t.Fatal("a second transfer was started")
			}
		})
	}
}

func TestStalledTransferStops(t *testing.T) {
	f := newFixture(t)
	f.respond = func(r *http.Request) *http.Response {
		resp := response(200, []byte("x"))
		resp.Body = brokenBody{bytes.NewReader(nil), func() error { <-r.Context().Done(); return r.Context().Err() }}
		return resp
	}
	j := &job{cfg: f.cfg, transport: f, stall: 20 * time.Millisecond}
	if _, _, err := j.download(context.Background(), media, filepath.Join(f.cfg.HoldingDir, partName), &progress{out: json.NewEncoder(io.Discard)}); err == nil {
		t.Fatal("a stalled transfer succeeded")
	}
}

func TestSourceLockIsShared(t *testing.T) {
	f := newFixture(t)
	release, busy, err := engine.TryLockSourceState(f.cfg.History.StateFile)
	if err != nil || busy {
		t.Fatal(busy, err)
	}
	_, errOut, code := f.run(context.Background(), "", "discover", "soundcloud-likes", "--recent-one")
	if code == 0 || !strings.Contains(errOut, "already syncing") || len(f.requests) != 0 {
		t.Fatalf("code %d, error %s", code, errOut)
	}
	release()
	_, revision := f.discover()
	f.audio = f.audioFile(".wav", "3")
	f.respond = func(r *http.Request) *http.Response {
		if strings.Contains(r.URL.Host, "sndcdn") {
			if _, busy, _ := engine.TryLockSourceState(f.cfg.History.StateFile); !busy {
				t.Error("the source is not locked during the transfer")
			}
		}
		return nil
	}
	if _, errOut, code := f.publish(revision, "907"); code != 0 {
		t.Fatal(errOut)
	}
}

func TestOnlyDocumentedCommandsRun(t *testing.T) {
	f := newFixture(t)
	config := f.config()
	for _, args := range [][]string{
		{}, {"--config"}, {"--config", config},
		{"--config", config, "library", "discover", "soundcloud-likes"},
		{"--config", config, "library", "publish", "soundcloud-likes", "--recent-one"},
		{"--config", config, "library", "publish", "soundcloud-likes", "--selection-stdin"},
		{"--config", config, "library", "publish", "soundcloud-likes", "--recent-one", "--selection-stdin"},
		{"--config", config, "library", "retry-playback", "soundcloud-likes", "--recent-one"},
		{"--config", config, "library", "discover", "other", "--recent-one"},
		{"--config", config, "library", "discover", "soundcloud-likes", "--recent-one", "--dry-run"},
	} {
		if err := run(context.Background(), args, strings.NewReader(""), io.Discard, io.Discard, f); !errors.Is(err, errUsage) {
			t.Errorf("%v: %v", args, err)
		}
	}
	good := selection(strings.Repeat("a", 64), "907")
	for _, in := range []string{
		"", "{}", good + "{}", good[:len(good)-1], strings.Replace(good, "907", "0907", 1),
		strings.Replace(good, `["907"]`, `["907","906"]`, 1), strings.Replace(good, `["907"]`, `[]`, 1), strings.Replace(good, `["907"]`, `[907]`, 1),
		strings.Replace(good, `{`, `{"ids":["906"],`, 1), strings.Replace(good, `{`, `{"IDS":["906"],`, 1), strings.Replace(good, `{`, `{"all":true,`, 1),
		strings.Replace(good, "aaaa", "AAAA", 1), good + strings.Repeat(" ", 5000),
	} {
		if _, _, code := f.run(context.Background(), in, "publish", "soundcloud-likes", "--selection-stdin", "--recent-one"); code != exitcode.InvalidUsage {
			t.Errorf("selection %.80q: code %d", in, code)
		}
	}
	if len(f.requests) != 0 {
		t.Fatal("an invalid command made a request")
	}
}

func TestConfigIsStrict(t *testing.T) {
	for name, edit := range map[string]func(*fixture, string) string{
		"unknown key": func(_ *fixture, s string) string {
			return strings.Replace(s, `{`, `{"apiUrl":"https://example.com",`, 1)
		},
		"repeated key":  func(_ *fixture, s string) string { return strings.Replace(s, `{`, `{"version":1,`, 1) },
		"trailing data": func(_ *fixture, s string) string { return s + "{}" },
		"null archive": func(_ *fixture, s string) string {
			return strings.Replace(s, `"archiveFile":""`, `"archiveFile":null`, 1)
		},
		"missing archive": func(_ *fixture, s string) string { return strings.Replace(s, `"archiveFile":"",`, "", 1) },
		"version":         func(_ *fixture, s string) string { return strings.Replace(s, `"version":1`, `"version":2`, 1) },
		"profile": func(_ *fixture, s string) string {
			return strings.Replace(s, "example-listener", "example-listener/likes", 1)
		},
		"cutoff":          func(_ *fixture, s string) string { return strings.Replace(s, `"905"`, `""`, 1) },
		"library holding": func(_ *fixture, s string) string { return strings.Replace(s, `/holding"`, `/library"`, 1) },
		"parent holding": func(f *fixture, s string) string {
			_ = os.Chmod(f.root, 0o700)
			return strings.Replace(s, f.cfg.HoldingDir, f.root, 1)
		},
		"relative holding": func(f *fixture, s string) string { return strings.Replace(s, f.cfg.HoldingDir, "holding", 1) },
		"linked holding": func(f *fixture, s string) string {
			_ = os.Symlink(f.cfg.HoldingDir, filepath.Join(f.root, "alias"))
			return strings.Replace(s, `/holding"`, `/alias"`, 1)
		},
		"shared holding": func(f *fixture, s string) string { _ = os.Chmod(f.cfg.HoldingDir, 0o755); return s },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			data, err := os.ReadFile(f.config())
			if err != nil {
				t.Fatal(err)
			}
			path := f.write("config.json", edit(f, string(data)))
			err = run(context.Background(), []string{"--config", path, "library", "discover", "soundcloud-likes", "--recent-one"}, strings.NewReader(""), io.Discard, io.Discard, f)
			if !errors.Is(err, errConfig) || len(f.requests) != 0 {
				t.Fatalf("error = %v, requests %v", err, f.requests)
			}
			t.Log(err)
		})
	}
	f := newFixture(t)
	path := f.config()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("accepted a configuration that others can read")
	}
	if _, err := loadConfig("config.json"); err == nil {
		t.Fatal("accepted a relative configuration path")
	}
}

// The offline build uses local fixtures for both HTTP and scdl.
func TestOfflineExecutable(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	root := filepath.Join(t.TempDir(), "offline")
	if out, err := exec.Command("go", "run", "./testdata/offline", root).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	configName := "config.json"
	command := func(in string, args ...string) (string, string, error) {
		cmd := exec.Command(filepath.Join(root, "bin", "udl-recent-likes"), append([]string{"--config", filepath.Join(realPath(t, root), configName), "library"}, args...)...)
		var out, errOut bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(in), &out, &errOut
		err := cmd.Run()
		return out.String(), errOut.String(), err
	}
	out, errOut, err := command("", "discover", "soundcloud-likes", "--recent-one")
	if err != nil {
		t.Fatal(errOut)
	}
	rows, revision := parseListing(t, out)
	if got := statuses(rows); got != "900009:unknown 900007:new 900006:long" {
		t.Fatalf("rows = %s", got)
	}
	publish := func() (string, string, error) {
		return command(selection(revision, "900007"), "publish", "soundcloud-likes", "--selection-stdin", "--recent-one")
	}
	if out, errOut, err = publish(); err != nil || !strings.Contains(out, `"publication":"published"`) {
		t.Fatalf("%v: %s", err, errOut)
	}
	if _, _, err := publish(); err == nil {
		t.Fatal("replay succeeded")
	}
	log, err := os.ReadFile(filepath.Join(root, "provider", "requests.log"))
	if err != nil || strings.Count(string(log), "original.wav") != 1 {
		t.Fatalf("requests: %s, %v", log, err)
	}

	// In scdl mode the same listing offers the track without a download.
	configName = "config-scdl.json"
	if out, errOut, err = command("", "discover", "soundcloud-likes", "--recent-one"); err != nil {
		t.Fatal(errOut)
	}
	rows, revision = parseListing(t, out)
	if got := statuses(rows); got != "900009:new 900007:new 900006:long" {
		t.Fatalf("rows = %s", got)
	}
	// Neither PATH nor an explicit override may launch an external downloader.
	decoy := filepath.Join(root, "bin", "scdl")
	if err := os.WriteFile(decoy, []byte("#!/bin/sh\ntouch \"$0.called\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(decoy)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("UDL_SCDL_BIN", decoy)
	version := filepath.Join(root, "provider", "scdl-version")
	if err := os.WriteFile(version, []byte("2.9.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stream := func() (string, string, error) {
		return command(selection(revision, "900009"), "publish", "soundcloud-likes", "--selection-stdin", "--recent-one")
	}
	if _, errOut, err := stream(); err == nil || !strings.Contains(errOut, "incompatible") {
		t.Fatalf("an old scdl was accepted: %v: %s", err, errOut)
	}
	// That refusal must leave the only transfer available.
	if entries, err := os.ReadDir(filepath.Join(root, "holding-scdl")); err != nil || len(entries) != 0 {
		t.Fatalf("holding folder has %v, %v", entries, err)
	}
	if err := os.WriteFile(version, []byte("3.0.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, errOut, err = stream(); err != nil || !strings.Contains(out, `"publication":"published"`) {
		t.Fatalf("%v: %s", err, errOut)
	}
	if _, err := os.Stat(decoy + ".called"); !os.IsNotExist(err) {
		t.Fatal("offline worker invoked an external scdl")
	}
	audio, err := os.ReadFile(filepath.Join(root, "provider", "original.wav"))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(root, "holding-scdl", "soundcloud-900009.wav"))
	if err != nil || !bytes.Equal(saved, audio) {
		t.Fatalf("expected the generated WAV: %v", err)
	}
}

func realPath(t *testing.T, path string) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return path
}
