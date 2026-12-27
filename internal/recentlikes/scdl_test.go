package recentlikes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
)

// fakeDir holds a program that stands in for scdl. The adapter remembers the
// first scdl it finds, so every test shares one and changes its behavior.
var fakeDir string

const fakeSCDL = `#!/bin/sh
case "$1" in
--version) echo 3.0.9; exit;;
-h) echo "--yt-dlp-args"; exit;;
esac
dir=$(dirname "$0")
echo run >> "$dir/runs"
env > "$dir/env"
printf '%s\n' "$@" > "$dir/args"
cp "$XDG_CONFIG_HOME/scdl/scdl.cfg" "$dir/scdl.cfg"
[ -f ../../claim.json ] && [ ! -f ../../receipt.json ] || exit 9
done_with() { printf '"%s"\t"%s"\n' "$1" "$PWD/$2" >> ` + engine.SCDLCompletedFile + `; }
. "$dir/behavior"
`

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "udl-fake-scdl-")
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "scdl"), []byte(fakeSCDL), 0o700)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// newSCDLFixture offers track 909 only as a stream. behavior is the shell code
// that the fake scdl runs in the stage.
func newSCDLFixture(t *testing.T, behavior string, audio []byte) *fixture {
	t.Helper()
	f := newFixture(t)
	f.cfg.TransferMode = transferSCDL
	for _, l := range f.likes {
		l.Track.Streamable, l.Track.Policy, l.Track.Sharing, l.Track.State = true, "ALLOW", "public", "finished"
		l.Track.FullDuration = json.Number(fmt.Sprint(l.Track.Duration))
	}
	f.likes[0].Track.Duration, f.likes[0].Track.FullDuration = 3000, "2953"
	f.likes[0].Track.HasDownloadsLeft = false
	t.Setenv("UDL_SCDL_BIN", filepath.Join(fakeDir, "scdl"))
	for _, name := range []string{"runs", "env", "args", "scdl.cfg"} {
		_ = os.Remove(filepath.Join(fakeDir, name))
	}
	for name, data := range map[string][]byte{"behavior": []byte(behavior), "audio": audio} {
		if err := os.WriteFile(filepath.Join(fakeDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func fakeOutput(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fakeDir, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func (f *fixture) holding() string {
	f.t.Helper()
	entries, err := os.ReadDir(f.cfg.HoldingDir)
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

func TestSCDLModeSavesAStreamOnce(t *testing.T) {
	cover := []string{"-f", "lavfi", "-i", "color=red:s=16x16", "-map", "0", "-map", "1", "-frames:v", "1", "-c:v", "mjpeg", "-disposition:v", "attached_pic"}
	for _, tc := range []struct {
		ext  string
		args []string
	}{{".m4a", append(cover, "-c:a", "aac")}, {".mp3", cover}} {
		t.Run(tc.ext, func(t *testing.T) {
			f := newSCDLFixture(t, `cp "$dir/audio" 909`+tc.ext+`; done_with 909 909`+tc.ext, nil)
			audio := f.audioFile(tc.ext, "3", tc.args...)
			if err := os.WriteFile(filepath.Join(fakeDir, "audio"), audio, 0o600); err != nil {
				t.Fatal(err)
			}
			// None of the user's own settings may reach scdl.
			home := t.TempDir()
			if err := os.MkdirAll(filepath.Join(home, "scdl"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "scdl", "scdl.cfg"), []byte("[scdl]\nauth_token = usersecret\nname_format = /usersecret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
				t.Setenv(name, home)
			}
			for _, name := range []string{"SCDL_CLIENT_ID", "HTTPS_PROXY", "PYTHONPATH", "NETRC", "CREDENTIALS_DIRECTORY"} {
				t.Setenv(name, "usersecret")
			}
			before := f.normal()

			_, revision := f.discover()
			out, errOut, code := f.publish(revision, "909")
			if code != 0 {
				t.Fatal(errOut)
			}
			sum := fmt.Sprintf("%x", sha256.Sum256(audio))
			want := `{"sourceId":"soundcloud-likes","tracks":[{"soundcloudId":"909","position":1,"title":"Newest","artist":"Example Artist","outcome":"new","publication":"published","playback":"unavailable","sha256":"` + sum + `"}]}` + "\n"
			if out != want {
				t.Fatalf("got  %s\nwant %s", out, want)
			}
			if saved, err := os.ReadFile(filepath.Join(f.cfg.HoldingDir, "soundcloud-909"+tc.ext)); err != nil || !bytes.Equal(saved, audio) {
				t.Fatalf("saved file: %v", err)
			}
			if got := f.holding(); got != "claim.json receipt.json soundcloud-909"+tc.ext {
				t.Fatalf("holding folder has %s", got)
			}
			if !strings.Contains(errOut, `"phase":"starting"`) || !strings.Contains(errOut, `"outcome":"success"`) {
				t.Errorf("progress = %s", errOut)
			}
			if f.normal() != before {
				t.Fatal("publication changed normal files")
			}
			if r := strings.Join(f.requests, " "); f.transfers() != 0 || strings.Contains(r, "/download") {
				t.Fatalf("the default transfer was used: %s", r)
			}

			env, args, cfg := fakeOutput(t, "env"), fakeOutput(t, "args"), fakeOutput(t, "scdl.cfg")
			if all := env + args + cfg; strings.Contains(all, "usersecret") || strings.Contains(all, home) {
				t.Fatalf("scdl got the user's settings:\n%s", all)
			}
			if !strings.Contains(cfg, "client_id = guest") || !strings.Contains("\n"+env, "\nHOME="+f.cfg.HoldingDir+"/"+scratchName+"/") {
				t.Fatalf("scdl is not isolated: %s\n%s", cfg, env)
			}
			if !strings.HasPrefix(args, "-l\nhttps://api.soundcloud.com/tracks/909\n--sync\n"+f.cfg.HoldingDir+"/"+scratchName+"/stage/") ||
				!strings.Contains(args, "--match-filter id=909") || strings.Contains(args, "\n-f\n") || strings.Contains(args, f.cfg.History.StateFile) {
				t.Fatalf("arguments = %s", args)
			}
			if os.Getenv("HOME") != home || os.Getenv("SCDL_CLIENT_ID") != "usersecret" {
				t.Fatal("the environment was not restored")
			}

			if _, _, code := f.publish(revision, "909"); code == 0 || fakeOutput(t, "runs") != "run\n" {
				t.Fatal("a second transfer was started")
			}
		})
	}
}

func TestSCDLModeEligibility(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*track)
		want string
	}{
		"stream only":      {func(*track) {}, "new"},
		"also a download":  {func(t *track) { t.Downloadable, t.HasDownloadsLeft = true, true }, "new"},
		"not streamable":   {func(t *track) { t.Streamable = false }, "unknown"},
		"snippet":          {func(t *track) { t.Policy = "SNIP" }, "unknown"},
		"blocked":          {func(t *track) { t.Policy = "BLOCK" }, "unknown"},
		"monetized":        {func(t *track) { t.Policy = "MONETIZE" }, "new"},
		"MONETIZE clip":    {func(t *track) { t.Policy, t.FullDuration = "MONETIZE", "200000" }, "unknown"},
		"unknown policy":   {func(t *track) { t.Policy = "OTHER" }, "unknown"},
		"no policy":        {func(t *track) { t.Policy = "" }, "unknown"},
		"private":          {func(t *track) { t.Sharing = "private" }, "unknown"},
		"no sharing":       {func(t *track) { t.Sharing = "" }, "unknown"},
		"processing":       {func(t *track) { t.State = "processing" }, "unknown"},
		"no state":         {func(t *track) { t.State = "" }, "unknown"},
		"preview":          {func(t *track) { t.FullDuration = "200000" }, "unknown"},
		"no full duration": {func(t *track) { t.FullDuration = "" }, "unknown"},
		"long":             {func(t *track) { t.Duration, t.FullDuration = 1200001, "1200001" }, "long"},
		"in the library":   {func(t *track) { t.Title = "Known" }, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSCDLFixture(t, "exit 1", nil)
			tc.edit(f.likes[0].Track)
			rows, revision := f.discover()
			if rows[0].ID != "909" || rows[0].Status != tc.want {
				t.Fatalf("row = %+v, want %s", rows[0], tc.want)
			}
			if tc.want == "new" {
				return
			}
			if _, _, code := f.publish(revision, "909"); code == 0 || fakeOutput(t, "runs") != "" || f.holding() != "" {
				t.Fatal("an ineligible track was accepted")
			}
		})
	}
}

func TestFailedSCDLTransferIsNeverRepeated(t *testing.T) {
	const save = `cp "$dir/audio" 909.wav; `
	for name, tc := range map[string]struct{ behavior, want string }{
		"failure":        {`echo "https://cf-media.sndcdn.com/a?signature=private" >&2; exit 3`, "exit code 3"},
		"saved, failure": {save + `done_with 909 909.wav; exit 1`, "exit code 1"},
		"nothing saved":  {`exit 0`, "without a record"},
		"other track":    {save + `done_with 910 909.wav`, "910"},
		"two tracks":     {save + `cp 909.wav 910.wav; done_with 909 909.wav; done_with 910 910.wav`, "910"},
		"extra file":     {save + `cp 909.wav other.wav; done_with 909 909.wav`, "no completion record"},
		"outside":        {save + `mv 909.wav ..; done_with 909 ../909.wav`, "path"},
		"not audio":      {`echo "<html>" > 909.mp3; done_with 909 909.mp3`, "not supported audio"},
		"half a file":    {`head -c 60000 "$dir/audio" > 909.wav; done_with 909 909.wav`, "damaged"},
		"wrong length":   {`ffmpeg -v error -i "$dir/audio" -t 2 909.wav; done_with 909 909.wav`, "wrong length"},
		"occupied":       {save + `echo mine > ../../soundcloud-909.wav; done_with 909 909.wav`, "save"},
		"interrupted":    {`echo x > "$dir/env.ready"; exec sleep 60`, "interrupted"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSCDLFixture(t, tc.behavior, nil)
			f.likes[0].Track.Duration, f.likes[0].Track.FullDuration = 8000, "8000"
			if err := os.WriteFile(filepath.Join(fakeDir, "audio"), f.audioFile(".wav", "8"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, revision := f.discover()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "interrupted" {
				ready := filepath.Join(fakeDir, "env.ready")
				_ = os.Remove(ready)
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(ready); err == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			start := time.Now()
			out, errOut, code := f.run(ctx, selection(revision, "909"), "publish", "soundcloud-likes", "--selection-stdin", "--recent-one")
			if code == 0 || out != "" || !strings.Contains(errOut, `"outcome":"failed"`) || !strings.Contains(errOut, tc.want) || strings.Contains(errOut, "signature") {
				t.Fatalf("code %d, output %q, error %s", code, out, errOut)
			}
			want := "claim.json"
			switch name {
			case "interrupted":
				if code != exitcode.Interrupted || time.Since(start) > 30*time.Second {
					t.Fatalf("code %d after %s", code, time.Since(start))
				}
			case "occupied":
				want += " soundcloud-909.wav"
				if data, _ := os.ReadFile(filepath.Join(f.cfg.HoldingDir, "soundcloud-909.wav")); string(data) != "mine\n" {
					t.Fatal("an existing file was replaced")
				}
			}
			if got := f.holding(); got != want {
				t.Fatalf("holding folder has %q, want %q", got, want)
			}
			if rows, _ := f.discover(); strings.Contains(statuses(rows), "new") {
				t.Fatal("a used holding folder still offers a track")
			}
			if _, _, code := f.publish(revision, "909"); code == 0 || fakeOutput(t, "runs") != "run\n" {
				t.Fatal("a second transfer was started")
			}
		})
	}
}

func TestSCDLModeChecksBeforeTheClaim(t *testing.T) {
	for name, edit := range map[string]func(*fixture){
		"track changed": func(f *fixture) { c := *f.likes[0].Track; c.ID = 1909; f.resolved = &c },
		"withdrawn":     func(f *fixture) { c := *f.likes[0].Track; c.Streamable = false; f.resolved = &c },
		"feed changed":  func(f *fixture) { f.likes[5].Track.Title = "Renamed" },
		"mode changed":  func(f *fixture) { f.cfg.TransferMode = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSCDLFixture(t, "exit 1", nil)
			_, revision := f.discover()
			edit(f)
			if _, _, code := f.publish(revision, "909"); code == 0 || fakeOutput(t, "runs") != "" || f.holding() != "" {
				t.Fatal("scdl was started or the holding folder was used")
			}
		})
	}
}

// With an empty ID the adapter would read the user's keychain.
func TestSCDLModeNeedsAGuestID(t *testing.T) {
	f := newSCDLFixture(t, "exit 1", nil)
	for _, id := range []string{"", " ", "a\nb"} {
		j := &job{cfg: f.cfg, transport: f, clientID: id}
		if _, _, err := j.transfer(context.Background(), *f.likes[0].Track, "", &progress{out: json.NewEncoder(io.Discard)}); err == nil || fakeOutput(t, "runs") != "" || f.holding() != "" {
			t.Fatalf("ID %q was used: %v", id, err)
		}
	}
}

func TestTransferModeConfiguration(t *testing.T) {
	f := newSCDLFixture(t, "exit 1", nil)
	_, scdl := f.discover()
	f.cfg.TransferMode = ""
	rows, normal := f.discover()
	if scdl == normal {
		t.Fatal("the revision does not cover the transfer mode")
	}
	if got := statuses(rows); got != "909:unknown 907:new 906:long" {
		t.Fatalf("default rows = %s", got)
	}
	// Neither new field takes part in default revisions.
	f.likes[0].Track.Streamable = false
	if _, again := f.discover(); again != normal {
		t.Fatal("streamable changes a default revision")
	}
	if data, err := json.Marshal([]any{f.cfg, f.likes[0]}); err != nil || strings.Contains(string(data), "transferMode") || strings.Contains(string(data), "streamable") {
		t.Fatalf("a default revision contains a new field: %s, %v", data, err)
	}

	f.cfg.TransferMode = "stream"
	if _, err := loadConfig(f.config()); err == nil || !strings.Contains(err.Error(), "transferMode") {
		t.Fatalf("error = %v", err)
	}
	odd := filepath.Join(f.root, "100% music")
	if err := os.Mkdir(odd, 0o700); err != nil {
		t.Fatal(err)
	}
	f.cfg.HoldingDir, f.cfg.TransferMode = odd, transferSCDL
	if _, err := loadConfig(f.config()); err == nil {
		t.Fatal("accepted a folder that scdl cannot use")
	}
	f.cfg.TransferMode = ""
	if _, err := loadConfig(f.config()); err != nil {
		t.Fatal(err)
	}
}
