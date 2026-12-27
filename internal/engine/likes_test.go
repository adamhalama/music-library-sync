package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
)

func isolateLikesTest(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "PATH"} {
		t.Setenv(key, root)
	}
}

func likesFixture(t *testing.T, ids ...string) LikesJob {
	isolateLikesTest(t)
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"scratch", "library"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var listing strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&listing, `{"id":%q,"title":"Title","uploader":"Artist","webpage_url":"https://soundcloud.com/artist/%s","ie_key":"Soundcloud"}`+"\n", id, id)
	}
	t.Setenv("LIKES", listing.String())
	t.Setenv("WARNING", "")
	script := `#!/bin/sh
for url do :; done
case "$url" in
 */likes) printf '%s' "$LIKES"; printf '%s' "$WARNING" >&2;;
 *) printf "%s" "$url" > "$HOME/rejected"; exit 99;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "yt-dlp"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	stubTrackDuration(t, func(_ context.Context, track SoundCloudRemoteTrack) (float64, string) {
		if !slices.Contains(ids, track.ID) || track.ID == "3" {
			t.Fatalf("unexpected duration probe for %s", track.ID)
		}
		if track.ID == "2" {
			return 1200.1, "Long"
		}
		return 1200, "Title"
	})
	count := len(ids)
	return LikesJob{
		ExpectedCount: &count,
		Source: config.Source{
			ID: LikesSourceID, Type: config.SourceTypeSoundCloud, Enabled: true,
			URL: "https://soundcloud.com/listener/likes", Adapter: config.AdapterSpec{Kind: "scdl"},
			TargetDir: filepath.Join(root, "library"),
		},
		Scratch:  filepath.Join(root, "scratch"),
		Download: func(context.Context, config.Source) error { t.Fatal("unexpected download"); return nil },
		PublishTrack: func(context.Context, string, string, string, string, string) (bool, error) {
			t.Fatal("unexpected publication")
			return false, nil
		}}
}

func writeLike(t *testing.T, s config.Source, id string) {
	t.Helper()
	path := filepath.Join(s.TargetDir, id+".mp3")
	if err := os.WriteFile(path, []byte("audio "+id), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.TargetDir, SCDLCompletedFile), []byte(fmt.Sprintf("%q\t%q\n", id, path)), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLikesOrderPublicationAndRetry(t *testing.T) {
	const newest = "9007199254740993"
	j := likesFixture(t, newest, "2", "3", "4", "5")
	library := j.Source.TargetDir
	for _, id := range []string{"3", "6"} {
		if err := os.WriteFile(filepath.Join(library, id+".mp3"), []byte("audio "+id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	j.State = []byte("soundcloud 3 3.mp3\nsoundcloud 6 6.mp3\n")
	var downloads []string
	j.Download = func(_ context.Context, s config.Source) error {
		id := filepath.Base(s.URL)
		downloads = append(downloads, id)
		writeLike(t, s, id)
		return nil
	}
	reject := true
	j.PublishTrack = func(_ context.Context, dir, dest, source, rel, sum string) (bool, error) {
		if filepath.Dir(dir) != j.Scratch || dest != library || source != LikesSourceID {
			t.Fatal("wrong publication roots or source")
		}
		data, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != sum {
			t.Fatal("unverified bytes")
		}
		if reject && rel == "4.mp3" {
			return false, errors.New("publication interrupted")
		}
		return true, os.Link(filepath.Join(dir, rel), filepath.Join(dest, rel))
	}
	result, err := j.Run(context.Background())
	if err == nil || !slices.Equal(downloads, []string{"5", "4", newest}) {
		t.Fatalf("downloads %v, error %v", downloads, err)
	}
	if result.SourceID != LikesSourceID || len(result.Tracks) != 5 || result.Tracks[0].SoundCloudID != newest {
		t.Fatal(result)
	}
	for i, want := range []string{"new", "skipped", "present", "failed", "new"} {
		row := result.Tracks[i]
		if row.Position != i+1 || row.Outcome != want || row.Artist != "Artist" {
			t.Fatal(row)
		}
		if want == "new" || want == "present" {
			if row.Publication != "published" || row.Playback != "pending" || len(row.SHA256) != 64 {
				t.Fatal(row)
			}
			if want == "new" {
				j.State = fmt.Appendf(j.State, "soundcloud %s %s\n", row.SoundCloudID, row.Relative)
			}
		} else if row.Publication != "unpublished" || row.SHA256 != "" || row.Relative != "" || row.Playback != "unavailable" {
			t.Fatal(row)
		}
	}
	payload, err := json.Marshal(result)
	if err != nil || !strings.Contains(string(payload), `"soundcloudId":"9007199254740993"`) || strings.Contains(string(payload), "audioId") || strings.Contains(string(payload), ".mp3") || strings.Contains(string(payload), result.Tracks[0].SHA256) {
		t.Fatalf("phone response %s", payload)
	}
	if _, err := os.Stat(filepath.Join(library, "4.mp3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed track published")
	}
	reject = false
	downloads = nil
	result, err = j.Run(context.Background())
	if err != nil || !slices.Equal(downloads, []string{"4"}) || result.Tracks[3].Outcome != "new" {
		t.Fatal(result, downloads, err)
	}
	for _, id := range []string{"3", "6"} {
		data, err := os.ReadFile(filepath.Join(library, id+".mp3"))
		if err != nil || string(data) != "audio "+id {
			t.Fatal("existing media changed")
		}
	}
	if entries, err := os.ReadDir(j.Scratch); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestLikesRejectIncompleteListing(t *testing.T) {
	for _, ids := range [][]string{{"1", "1"}, {"1", "bad"}, {"1"}} {
		j := likesFixture(t, ids...)
		if len(ids) == 1 {
			t.Setenv("WARNING", "partial list")
		}
		if _, err := j.Run(context.Background()); !errors.Is(err, errIncompleteSoundCloudList) {
			t.Fatal(err)
		}
	}
}

func TestLikesRejectUnsafeInputs(t *testing.T) {
	j := likesFixture(t, "1")
	for _, change := range []func(*LikesJob){
		func(j *LikesJob) { j.State = []byte("soundcloud 1 a.mp3\nsoundcloud 2 A.mp3\n") },
		func(j *LikesJob) { j.Source.Enabled = false },
		func(j *LikesJob) { j.Source.Adapter.ExtraArgs = []string{"-t"} },
		func(j *LikesJob) { j.ExpectedCount = nil },
		func(j *LikesJob) { j.Source.ID = "other" },
		func(j *LikesJob) { j.Source.URL = "https://soundcloud.com/listener/sets/mix" },
		func(j *LikesJob) { j.Source.Sync.AppendOnly = true },
		func(j *LikesJob) { j.Source.Adapter.Kind = "scdl-freedl" },
		func(j *LikesJob) { j.Scratch = j.Source.TargetDir },
		func(j *LikesJob) { j.Scratch = filepath.Dir(j.Source.TargetDir) },
		func(j *LikesJob) { j.State = []byte("soundcloud 1 ../outside.mp3\n") },
		func(j *LikesJob) { j.State = []byte("soundcloud 1 a.mp3\nsoundcloud 1 b.mp3\n") },
	} {
		copy := j
		change(&copy)
		if _, err := copy.Run(context.Background()); err == nil {
			t.Fatal("unsafe job accepted")
		}
	}
}

func TestLikesInterruptedOrMissingCompletion(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		j := likesFixture(t, "1")
		ctx, cancel := context.WithCancel(context.Background())
		j.Download = func(_ context.Context, s config.Source) error {
			if interrupt {
				writeLike(t, s, "1")
				cancel()
			}
			return nil
		}
		result, err := j.Run(ctx)
		cancel()
		if err == nil || len(result.Tracks) != 1 || interrupt && !errors.Is(err, context.Canceled) || result.Tracks[0].Outcome != "failed" {
			t.Fatal(result, err)
		}
		if entries, err := os.ReadDir(j.Source.TargetDir); err != nil || len(entries) != 0 {
			t.Fatal(entries, err)
		}
	}
}

func TestLikesVerifyPublisherNoOp(t *testing.T) {
	j := likesFixture(t, "1")
	j.Download = func(_ context.Context, s config.Source) error { writeLike(t, s, "1"); return nil }
	j.PublishTrack = func(context.Context, string, string, string, string, string) (bool, error) { return false, nil }
	for _, data := range []string{"wrong", "audio 1"} {
		if err := os.WriteFile(filepath.Join(j.Source.TargetDir, "1.mp3"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		result, err := j.Run(context.Background())
		if len(result.Tracks) != 1 {
			t.Fatal(result, err)
		}
		row := result.Tracks[0]
		if data == "wrong" {
			if err == nil || row.Publication != "unpublished" || row.SHA256 != "" {
				t.Fatal(row, err)
			}
		} else if err != nil || row.Outcome != "present" || row.Publication != "published" {
			t.Fatal(row, err)
		}
	}
}

func TestLikesRejectUnexpectedProbe(t *testing.T) {
	j := likesFixture(t, "1")
	// Exercise the real metadata parser with only the rejecting fixture on PATH.
	stubTrackDuration(t, lookupSoundCloudTrackDuration)
	result, err := j.Run(context.Background())
	rejected, readErr := os.ReadFile(filepath.Join(os.Getenv("HOME"), "rejected"))
	if readErr != nil || string(rejected) != "https://soundcloud.com/artist/1" {
		t.Fatal("expected a rejected metadata probe", readErr)
	}
	if err == nil || len(result.Tracks) != 1 || result.Tracks[0].Outcome != "failed" || result.Tracks[0].Publication != "unpublished" {
		t.Fatal(result, err)
	}
}

func TestLikesProfileAndCleanTruncation(t *testing.T) {
	j := likesFixture(t, "2", "1")
	listing := os.Getenv("LIKES")
	first, _, _ := strings.Cut(listing, "\n")
	t.Setenv("LIKES", first+"\n")
	if _, err := j.Run(context.Background()); !errors.Is(err, errIncompleteSoundCloudList) {
		t.Errorf("accepted a partial listing: %v", err)
	}
	j.Source.URL = "https://soundcloud.com/listener"
	j.Source.Adapter.ExtraArgs = []string{"-f"}
	t.Setenv("LIKES", listing)
	j.State = []byte("soundcloud 1 song.mp3\n")
	stageTestWrite(t, filepath.Join(j.Source.TargetDir, "song.mp3"), "audio")
	result, err := j.Run(context.Background())
	if err != nil || len(result.Tracks) != 2 || result.Tracks[0].Outcome != "skipped" || result.Tracks[1].Outcome != "present" {
		t.Fatal(result, err)
	}
}

func TestLikesRecoveryRequiresDurableDestination(t *testing.T) {
	file := VerifiedMedia{Path: "track.m4a", SHA256: strings.Repeat("a", 64), Size: 100}
	p := likesPublication{path: filepath.Join(t.TempDir(), "likes.scdl"), files: map[string]VerifiedMedia{"123": file}}
	if err := p.saveRecord(); err != nil {
		t.Fatal(err)
	}
	syncErr := errors.New("directory sync failed")
	err := p.load(func(got VerifiedMedia) error {
		if got != file {
			t.Fatal("wrong recovery identity")
		}
		return syncErr
	})
	if !errors.Is(err, syncErr) || p.recovered || len(p.state) != 0 {
		t.Fatal("recovered a row without a durable destination", err)
	}
}
