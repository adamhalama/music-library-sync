package engine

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

	"github.com/jaa/update-downloads/internal/config"
)

type setTransport func(*http.Request) (*http.Response, error)

func (f setTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type setAdapter struct {
	fakeAdapter
	launcher string
}

func (a setAdapter) BuildExecSpec(src config.Source, _ config.Defaults, _ time.Duration) (ExecSpec, error) {
	if !src.AppendOnlyStaging || !src.Sync.AppendOnly || src.URL != "https://api.soundcloud.com/tracks/303" || len(src.SelectedPlaylistIDs) != 0 ||
		filepath.Dir(src.StateFile) != filepath.Dir(src.TargetDir) || filepath.Dir(src.DownloadArchivePath) != filepath.Dir(src.TargetDir) {
		return ExecSpec{}, errors.New("expected an isolated track transfer")
	}
	return ExecSpec{Bin: a.launcher, Dir: src.TargetDir, Args: []string{"-l", src.URL, src.StateFile, src.DownloadArchivePath}}, nil
}

type setRunner struct {
	t     *testing.T
	count int
}

func (r *setRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	r.count++
	if strings.Contains(strings.Join(spec.Args, " ")+spec.DisplayCommand, "s-hidden") || spec.Args[1] != "udl-private-track" {
		r.t.Fatal("private address in process arguments")
	}
	result := NewSubprocessRunner(nil, io.Discard, io.Discard).Run(ctx, spec)
	if result.ExitCode != 0 {
		r.t.Logf("exit %d, %v, %s", result.ExitCode, result.Err, result.StderrTail)
	}
	return result
}

func phoneSetFixture(t *testing.T) (config.Config, config.Source, *Syncer, *setRunner, *string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("CREDENTIALS_DIRECTORY", root)
	t.Setenv("SCDL_CLIENT_ID", "")
	src := config.Source{ID: "set", Enabled: true, Type: config.SourceTypeSoundCloud,
		URL: "https://soundcloud.com/artist/sets/songs/s-hidden-set", TargetDir: filepath.Join(root, "audio"),
		StateFile: "set.sync.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}, Sync: config.SyncPolicy{AppendOnly: true}}
	if err := os.Mkdir(src.TargetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Defaults.StateDir, cfg.Defaults.ArchiveFile = root, "archive.txt"
	cfg.Sources = []config.Source{src}
	for path, data := range map[string]string{
		"soundcloud-client-id": "guest-credential", src.StateFile: "soundcloud 101 /old/File.mp3\r\nsoundcloud 100 /old/Removed.wav\n", "set.archive.txt": "soundcloud 202\n",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	launcher := filepath.Join(root, "download")
	script := `#!/usr/bin/env python3
import os, sys, shutil, subprocess
from pathlib import Path
assert sys.argv[2] == "https://api.soundcloud.com/tracks/303?secret_token=s-hidden-track"
assert "s-hidden" not in repr(dict(os.environ))
if shutil.which("ps"):
    try:
        args = subprocess.check_output(["ps", "-ww", "-p", str(os.getpid()), "-o", "command="])
    except PermissionError:
        pass  # sandboxed macOS blocks execution of the privileged ps binary
    else:
        assert b"s-hidden" not in args
assert Path(sys.argv[3]).read_bytes() == b""
assert "soundcloud 101" in Path(sys.argv[4]).read_text() and "soundcloud 202" in Path(sys.argv[4]).read_text()
name = "New [303].m4a"
shutil.copyfile(Path.home() / "fixture.m4a", name)
Path("New [303].jpg").write_bytes(b"cover")
Path(sys.argv[3]).write_text("soundcloud 303 " + name + "\n")
`
	if err := os.WriteFile(launcher, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &setRunner{t: t}
	syncer := NewSyncer(map[string]Adapter{"scdl": setAdapter{launcher: launcher}}, runner, nil)
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	playlist := `{"kind":"playlist","id":9,"permalink_url":"https://soundcloud.com/artist/sets/songs/s-hidden-set","secret_token":"s-hidden-set","track_count":7,"tracks":[{"id":101},{"id":303},{"id":202},{"id":303},{"id":404},{"id":505},{"id":606}]}`
	http.DefaultTransport = setTransport(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if r.URL.Host != "api-v2.soundcloud.com" || r.URL.Scheme != "https" || q.Get("client_id") != "guest-credential" || r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected API request")
		}
		var body string
		switch r.URL.Path {
		case "/resolve":
			if q.Get("url") != src.URL {
				t.Fatal("wrong set")
			}
			body = playlist
		case "/tracks":
			if q.Get("ids") != "101,303,202,404,505,606" || q.Get("playlistId") != "9" || q.Get("playlistSecretToken") != "s-hidden-set" {
				t.Fatal("invalid membership lookup")
			}
			var tracks []phoneSetTrack
			for _, id := range []uint64{606, 505, 404, 303, 202, 101} {
				if strings.Contains(playlist, `"subset":true`) && (id == 101 || id == 505) {
					continue
				}
				track := phoneSetTrack{ID: id, Duration: 4000, FullDuration: 4000, Kind: "track", Title: fmt.Sprintf("Track %d", id), Streamable: true, Sharing: "public", Policy: "MONETIZE", State: "finished"}
				switch id {
				case 303:
					track.Sharing, track.Secret, track.Title = "private", "s-hidden-track", "New"
				case 505:
					track.Title = "The Recording"
				case 606:
					track.Duration = 1200001
				}
				tracks = append(tracks, track)
			}
			data, _ := json.Marshal(tracks)
			body = string(data)
		default:
			t.Fatal("unrecognized API request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return cfg, src, syncer, runner, &playlist
}

func setRequest(t *testing.T, src config.Source, out io.Writer, revision string, ids ...string) *PublicationRequest {
	t.Helper()
	r, err := NewPublicationRequest(src, revision, ids, out)
	if err != nil {
		t.Fatal(err)
	}
	r.PhoneKnown = map[string]bool{"404": true}
	r.PhoneProtected = []string{"artist - THE-recording (Master).wav"}
	r.phoneApproval = func(map[string]int) error { return nil }
	return r
}

func discoverSet(t *testing.T, cfg config.Config, src config.Source, s *Syncer, approved bool) string {
	t.Helper()
	var out bytes.Buffer
	r := setRequest(t, src, &out, "")
	r.PhoneApproved = map[string]bool{"303": approved}
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, r, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "s-hidden") || strings.Contains(out.String(), "guest-credential") {
		t.Fatal("secret in discovery")
	}
	dec := json.NewDecoder(&out)
	for i, status := range []string{"present", "new", "present", "repeat", "present", "unknown", "long"} {
		var row struct {
			Status, SoundCloudID string
			Position             int
		}
		if err := dec.Decode(&row); err != nil || row.Status != status || row.Position != i+1 || row.SoundCloudID == "" {
			t.Fatalf("row %d: %+v, %v", i, row, err)
		}
	}
	var complete struct {
		Revision string
		Count    int
	}
	if err := dec.Decode(&complete); err != nil || complete.Count != 7 || len(complete.Revision) != 64 {
		t.Fatal("incomplete set")
	}
	return complete.Revision
}

func TestPhoneSoundCloudSelection(t *testing.T) {
	cfg, src, s, runner, playlist := phoneSetFixture(t)
	rev := discoverSet(t, cfg, src, s, false)
	publish := func([]VerifiedTrack) error { t.Fatal("unexpected publication"); return nil }
	for _, id := range []string{"101", "202", "404", "505", "606", "999"} {
		r := setRequest(t, src, io.Discard, rev, id)
		if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, r, publish); err == nil {
			t.Fatalf("accepted %s", id)
		}
	}
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, nil, publish); err == nil {
		t.Fatal("accepted full sync")
	}
	r := setRequest(t, src, io.Discard, rev, "303")
	if err := appendLine(filepath.Join(cfg.Defaults.StateDir, "set.archive.txt"), "soundcloud 303\n"); err != nil {
		t.Fatal(err)
	}
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, r, publish); !errors.Is(err, ErrDiscoveryChanged) {
		t.Fatalf("history change: %v", err)
	}
	*playlist = strings.Replace(*playlist, `"track_count":7`, `"track_count":8`, 1)
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, setRequest(t, src, io.Discard, ""), nil); !errors.Is(err, errSetListing) {
		t.Fatal("incomplete set accepted")
	}
	if runner.count != 0 {
		t.Fatal("unapproved transfer")
	}
}

func TestPhoneSoundCloudPrivateTransfer(t *testing.T) {
	for _, name := range []string{"ffmpeg", "ffprobe", "python3"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " unavailable")
		}
	}
	cfg, src, s, runner, _ := phoneSetFixture(t)
	root := cfg.Defaults.StateDir
	if data, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=4", "-c:a", "aac", filepath.Join(root, "fixture.m4a")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, data)
	}
	rev := discoverSet(t, cfg, src, s, false)
	var out bytes.Buffer
	stop := errors.New("publication interrupted")
	var saved VerifiedMedia
	approve := func(tracks []VerifiedTrack) error {
		if len(tracks) != 2 || tracks[0].ID != "303" || tracks[0].Position != 2 || tracks[1].Position != 4 || tracks[0].Media != tracks[1].Media || tracks[0].Media.Size <= 0 || !lowerSHA256(tracks[0].Media.SHA256) {
			t.Fatalf("tracks %+v", tracks)
		}
		if release, busy, err := TryLockSourceState(filepath.Join(root, src.StateFile)); !busy {
			if release != nil {
				release()
			}
			t.Fatalf("expected source lock contention, got %v", err)
		}
		saved = tracks[0].Media
		return stop
	}
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, setRequest(t, src, &out, rev, "303"), approve); !errors.Is(err, stop) {
		t.Fatalf("transfer: %v, %s", err, out.String())
	}
	if runner.count != 1 || strings.Contains(out.String(), "s-hidden") || !strings.Contains(out.String(), `"phase":"finished"`) {
		t.Fatalf("unexpected progress: %s", out.String())
	}
	for path, want := range map[string]string{
		src.StateFile:     "soundcloud 101 /old/File.mp3\r\nsoundcloud 100 /old/Removed.wav\nsoundcloud 303 " + filepath.Join(src.TargetDir, "New [303].m4a") + "\n",
		"set.archive.txt": "soundcloud 202\nsoundcloud 303\n",
	} {
		got, err := os.ReadFile(filepath.Join(root, path))
		if err != nil || string(got) != want {
			t.Fatalf("unexpected %s: %q, %v", path, got, err)
		}
	}
	rev = discoverSet(t, cfg, src, s, true)
	retry := setRequest(t, src, &out, rev, "303")
	retry.PhoneApproved = map[string]bool{"303": true}
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, retry, approve); !errors.Is(err, stop) || runner.count != 1 {
		t.Fatalf("retry %v, downloads %d", err, runner.count)
	}
	if err := os.WriteFile(filepath.Join(src.TargetDir, saved.Path), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := setRequest(t, src, io.Discard, rev, "303")
	r.PhoneApproved = retry.PhoneApproved
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, r, approve); err == nil || runner.count != 1 {
		t.Fatal("changed recording reused")
	}
}

func TestPhoneSoundCloudRejectsDifferentSet(t *testing.T) {
	cfg, src, s, runner, playlist := phoneSetFixture(t)
	original := *playlist
	*playlist = strings.Replace(original, "/s-hidden-set", "", 1)
	discoverSet(t, cfg, src, s, false) // canonical path with an exact secret token
	*playlist = strings.Replace(original, "{", `{"subset":true,`, 1)
	discoverSet(t, cfg, src, s, false) // omitted 101 stays present, 505 remains unavailable
	for _, wrong := range []string{
		strings.Replace(original, "/s-hidden-set", "/s-different-set", 1),
		strings.Replace(strings.Replace(original, "/s-hidden-set", "", 1), `"secret_token":"s-hidden-set"`, `"secret_token":""`, 1),
		strings.Replace(original, `"secret_token":"s-hidden-set"`, `"secret_token":"s-different-set"`, 1),
		strings.Replace(original, "/sets/songs/", "/sets/another/", 1),
	} {
		*playlist = wrong
		var out bytes.Buffer
		if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, setRequest(t, src, &out, ""), nil); !errors.Is(err, errSetListing) || out.Len() != 0 || runner.count != 0 {
			t.Fatal("accepted a different SoundCloud set")
		}
	}
}

func TestPhoneSoundCloudUnverifiedDownload(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	for name, extra := range map[string]string{
		"invalid media":     "",
		"wrong provider ID": "Path(sys.argv[3]).write_text('soundcloud 999 ' + name + '\\n')\n",
		"extra recording":   "Path(sys.argv[3]).open('a').write('soundcloud 404 other.mp3\\n')\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, src, s, runner, _ := phoneSetFixture(t)
			root := cfg.Defaults.StateDir
			if err := os.WriteFile(filepath.Join(root, "fixture.m4a"), []byte("invalid"), 0o600); err != nil {
				t.Fatal(err)
			}
			if extra != "" {
				if err := appendLine(filepath.Join(root, "download"), extra); err != nil {
					t.Fatal(err)
				}
			}
			before, err := readPhoneSetHistory(filepath.Join(root, src.StateFile), filepath.Join(root, "set.archive.txt"), src)
			if err != nil {
				t.Fatal(err)
			}
			rev := discoverSet(t, cfg, src, s, false)
			var out bytes.Buffer
			err = s.WithPhoneSoundCloud(context.Background(), cfg, src, setRequest(t, src, &out, rev, "303"), func([]VerifiedTrack) error {
				t.Fatal("published an unverified recording")
				return nil
			})
			if err == nil || runner.count != 1 || !strings.Contains(out.String(), `"outcome":"failed"`) || strings.Contains(out.String(), "s-hidden") {
				t.Fatalf("unexpected result %v, %d downloads, %s", err, runner.count, out.String())
			}
			after, err := readPhoneSetHistory(before.state, filepath.Join(root, "set.archive.txt"), src)
			if err != nil || after.digest != before.digest {
				t.Fatal("history changed after failed verification")
			}
			if entries, err := os.ReadDir(src.TargetDir); err != nil || len(entries) != 0 {
				t.Fatal("unverified file retained")
			}
			if _, err := os.Lstat(before.receipt("303")); !os.IsNotExist(err) {
				t.Fatal("unverified receipt retained")
			}
		})
	}
}

func TestPhoneSoundCloudEligibility(t *testing.T) {
	full := phoneSetTrack{Kind: "track", Title: "Title", Duration: 120000, FullDuration: 120000, Sharing: "public", Policy: "ALLOW", Streamable: true, State: "finished"}
	if full.status() != "new" {
		t.Fatal("rejected full public recording")
	}
	for _, change := range []func(*phoneSetTrack){
		func(t *phoneSetTrack) { t.Sharing = "private" },
		func(t *phoneSetTrack) { t.Sharing, t.Secret = "private", "s-secret&other=1" },
		func(t *phoneSetTrack) { t.Policy = "SNIP" },
		func(t *phoneSetTrack) { t.Duration = 30000 },
		func(t *phoneSetTrack) { t.FullDuration = 0 },
		func(t *phoneSetTrack) { t.Streamable = false },
	} {
		candidate := full
		change(&candidate)
		if candidate.status() != "unknown" {
			t.Fatalf("accepted unavailable recording %+v", candidate)
		}
	}
}

func TestPhoneSetRecoverAppend(t *testing.T) {
	for _, how := range []string{"before archive", "after link", "changed"} {
		t.Run(how, func(t *testing.T) {
			cfg, src, s, runner, _ := phoneSetFixture(t)
			root := cfg.Defaults.StateDir
			stage, err := openDownloadStage(src.TargetDir, src.ID)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(stage.dir, "downloads")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			f := VerifiedMedia{Path: "New [303].m4a", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}
			path := filepath.Join(dir, f.Path)
			if err := os.WriteFile(path, []byte("abc"), 0600); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(setReceipt{Media: f, Stage: filepath.Base(stage.dir)})
			state := filepath.Join(root, src.StateFile)
			if err := os.WriteFile(state+".303.media.json", data, 0600); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(root, "set.archive.txt")
			if how != "before archive" {
				if err := appendLine(archive, "soundcloud 303\n"); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(path, filepath.Join(src.TargetDir, f.Path)); err != nil {
					t.Fatal(err)
				}
			}
			if how == "changed" {
				if err := os.WriteFile(path, []byte("xyz"), 0600); err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				r := setRequest(t, src, &out, "")
				r.PhoneApproved = map[string]bool{"303": true}
				if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, r, nil); err != nil || !strings.Contains(out.String(), `"status":"unknown"`) || strings.Contains(out.String(), `"status":"new"`) {
					t.Fatal("damaged receipt affected listing", err)
				}
				return
			}
			discoverSet(t, cfg, src, s, true)
			discoverSet(t, cfg, src, s, true)
			for _, p := range []string{archive, state} {
				b, _ := os.ReadFile(p)
				if bytes.Count(b, []byte("soundcloud 303")) != 1 {
					t.Fatal("wrong history")
				}
			}
			if runner.count != 0 {
				t.Fatal("transferred again")
			}
		})
	}
}

func TestPhoneSetRetryAfterArchiveFailure(t *testing.T) {
	for _, name := range []string{"ffmpeg", "ffprobe", "python3"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " unavailable")
		}
	}
	cfg, src, s, runner, _ := phoneSetFixture(t)
	root := cfg.Defaults.StateDir
	if err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=4", "-c:a", "aac", filepath.Join(root, "fixture.m4a")).Run(); err != nil {
		t.Fatal(err)
	}
	// Make the live archive unavailable after preflight, inside the fake adapter.
	if err := appendLine(filepath.Join(root, "download"), "a = Path.home() / 'set.archive.txt'\na.rename(a.with_suffix('.saved'))\na.mkdir()\n"); err != nil {
		t.Fatal(err)
	}
	rev := discoverSet(t, cfg, src, s, false)
	var saved VerifiedMedia
	publish := func(tracks []VerifiedTrack) error { saved = tracks[0].Media; return nil }
	req := setRequest(t, src, io.Discard, rev, "303")
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, req, publish); err == nil || saved.Path != "" {
		t.Fatal("published despite unavailable archive")
	}
	data, err := os.ReadFile(filepath.Join(root, src.StateFile+".303.media.json"))
	var receipt setReceipt
	if err != nil || json.Unmarshal(data, &receipt) != nil {
		t.Fatal("missing receipt", err)
	}
	staged := filepath.Join(src.TargetDir, receipt.Stage, "downloads", receipt.Media.Path)
	original, err := os.Stat(staged)
	if err != nil {
		t.Fatal("lost verified staged file", err)
	}
	if err := os.Remove(filepath.Join(root, "set.archive.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "set.archive.saved"), filepath.Join(root, "set.archive.txt")); err != nil {
		t.Fatal(err)
	}
	// A short write can also leave only the start of the archive or
	// state row. Each retry must finish that row without repeating it.
	archive := filepath.Join(root, "set.archive.txt")
	if err := appendLine(archive, "soundcloud 30"); err != nil {
		t.Fatal(err)
	}
	discoverSet(t, cfg, src, s, true)
	state := filepath.Join(root, src.StateFile)
	data, err = os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(state, int64(len(data)-6)); err != nil {
		t.Fatal(err)
	}
	partial, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Clone(partial)
	changed[0] = 'X'
	if err := os.WriteFile(state, changed, 0600); err != nil {
		t.Fatal(err)
	}
	guard := setRequest(t, src, io.Discard, "")
	guard.PhoneApproved = map[string]bool{"303": true}
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, guard, nil); err == nil {
		t.Fatal("repaired changed prefix")
	}
	if got, _ := os.ReadFile(state); !bytes.Equal(got, changed) {
		t.Fatal("changed prior history")
	}
	if err := os.WriteFile(state, partial, 0600); err != nil {
		t.Fatal(err)
	}
	rev = discoverSet(t, cfg, src, s, true)
	if got, err := os.ReadFile(state); err != nil || !bytes.Equal(got, data) {
		t.Fatal("did not finish partial state row", err)
	}
	if got, err := os.ReadFile(archive); err != nil || string(got) != "soundcloud 202\nsoundcloud 303\n" {
		t.Fatal("wrong archive", err)
	}
	req = setRequest(t, src, io.Discard, rev, "303")
	req.PhoneApproved = map[string]bool{"303": true}
	if err := s.WithPhoneSoundCloud(context.Background(), cfg, src, req, publish); err != nil || runner.count != 1 || saved != receipt.Media {
		t.Fatalf("retry %v, transfers %d, media %+v", err, runner.count, saved)
	}
	final, err := os.Stat(filepath.Join(src.TargetDir, saved.Path))
	if err != nil || !os.SameFile(original, final) {
		t.Fatal("did not reuse original file", err)
	}
}
