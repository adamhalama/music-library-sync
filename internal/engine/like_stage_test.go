package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
)

func testStageLikeSHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func testStageLikeTrack(t *testing.T) SoundCloudRemoteTrack {
	t.Helper()
	isolateLikesTest(t)
	stubTrackDuration(t, func(context.Context, SoundCloudRemoteTrack) (float64, string) {
		t.Fatal("unexpected staging probe")
		return 0, ""
	})
	return SoundCloudRemoteTrack{
		ID:    "123456789",
		Title: "Sample Track",
		URL:   "https://soundcloud.com/sample-artist/sample-track",
	}
}

func TestStageLikeSuccess(t *testing.T) {
	track := testStageLikeTrack(t)
	scratch := stageTestCanonical(t, t.TempDir())
	rel := filepath.Join("Artist", "Café [123456789].m4a")
	got, sum, err := stageLike(context.Background(), scratch, track, func(_ context.Context, s config.Source) error {
		if err := config.ValidateDownloaderArgs(s); err != nil {
			t.Fatal(err)
		}
		if s.ID != LikesSourceID || s.URL != track.URL || s.Type != config.SourceTypeSoundCloud || !s.Enabled ||
			s.TargetDir != scratch || s.DownloadStageDir != scratch || s.Adapter.Kind != "scdl" || len(s.Adapter.ExtraArgs) != 0 ||
			s.Sync.BreakOnExisting == nil || *s.Sync.BreakOnExisting {
			t.Fatalf("unexpected disposable source: %+v", s)
		}
		if s.StateFile != filepath.Join(scratch, scdlPrivateState) || s.DownloadArchivePath != filepath.Join(scratch, scdlPrivateArchive) ||
			stageTestRead(t, s.StateFile) != "" || stageTestRead(t, s.DownloadArchivePath) != "" {
			t.Fatal("state and archive must start empty inside scratch")
		}
		stageTestWrite(t, filepath.Join(scratch, rel), "audio")
		stageTestWrite(t, filepath.Join(scratch, "cover.jpg"), "cover")
		stageTestWrite(t, filepath.Join(scratch, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", track.ID, rel))
		return nil
	})
	if err != nil || got != rel || sum != testStageLikeSHA256("audio") {
		t.Fatal(got, sum, err)
	}
}

func TestStageLikeRejectsInvalidInputs(t *testing.T) {
	track := testStageLikeTrack(t)
	scratch := stageTestCanonical(t, t.TempDir())
	occupied := stageTestCanonical(t, t.TempDir())
	stageTestWrite(t, filepath.Join(occupied, "existing.mp3"), "audio")
	alias := filepath.Join(occupied, "alias")
	if err := os.Symlink(scratch, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ dir, id, url string }{
		{"relative", track.ID, track.URL}, {alias, track.ID, track.URL}, {occupied, track.ID, track.URL},
		{scratch, "1e2", track.URL}, {scratch, track.ID, "https://example.org/user/track"},
		{scratch, track.ID, "https://soundcloud.com/user/sets/mix"},
	} {
		_, _, err := stageLike(context.Background(), tc.dir, SoundCloudRemoteTrack{ID: tc.id, URL: tc.url}, func(context.Context, config.Source) error { t.Fatal("unexpected download"); return nil })
		if err == nil {
			t.Fatal(tc)
		}
	}
}

func TestStageLikeRejectsUnverifiedMedia(t *testing.T) {
	track := testStageLikeTrack(t)
	for _, tc := range []string{"missing report", "malformed", "wrong ID", "duplicate", "extra media", "mismatch marker", "download failure", "empty", "missing media", "outside", "traversal", "control", "sidecar", "partial", "unknown extension", "symlink", "directory link", "report link", "interrupted"} {
		t.Run(tc, func(t *testing.T) {
			scratch := stageTestCanonical(t, t.TempDir())
			rel, sum, err := stageLike(context.Background(), scratch, track, func(_ context.Context, s config.Source) error {
				path := filepath.Join(s.TargetDir, "song.mp3")
				report := filepath.Join(s.TargetDir, SCDLCompletedFile)
				stageTestWrite(t, path, "audio")
				id := track.ID
				switch tc {
				case "missing report":
					return nil
				case "malformed":
					stageTestWrite(t, report, "invalid")
					return nil
				case "wrong ID":
					id = "999"
				case "extra media":
					stageTestWrite(t, filepath.Join(scratch, "other.mp3"), "extra")
				case "mismatch marker":
					stageTestWrite(t, filepath.Join(scratch, soundCloudSelectionMismatch), "")
				case "empty":
					stageTestWrite(t, path, "")
				case "missing media":
					path = "absent.mp3"
				case "outside":
					path = filepath.Join(t.TempDir(), "song.mp3")
					stageTestWrite(t, path, "outside")
				case "traversal":
					path = "sub/../song.mp3"
				case "control":
					path = s.StateFile
					stageTestWrite(t, path, "state")
				case "sidecar", "partial", "unknown extension":
					ext := map[string]string{"sidecar": ".jpg", "partial": ".part", "unknown extension": ".bin"}[tc]
					if err := os.Rename(path, path+ext); err != nil {
						t.Fatal(err)
					}
					path += ext
				case "symlink", "directory link":
					target, link := path, filepath.Join(scratch, "alias.mp3")
					if tc == "directory link" {
						target, link = scratch, filepath.Join(scratch, "alias")
					}
					if err := os.Symlink(target, link); err != nil {
						t.Fatal(err)
					}
					path = link
					if tc == "directory link" {
						path = filepath.Join(link, "song.mp3")
					}
				case "report link":
					outside := filepath.Join(t.TempDir(), "report")
					stageTestWrite(t, outside, fmt.Sprintf("%q\t%q\n", id, path))
					return os.Symlink(outside, report)
				}
				line := fmt.Sprintf("%q\t%q\n", id, path)
				if tc == "duplicate" {
					line += line
				}
				stageTestWrite(t, report, line)
				if tc == "download failure" {
					return errors.New("scdl failed")
				}
				if tc == "interrupted" {
					return ErrInterrupted
				}
				return nil
			})
			if err == nil || rel != "" || sum != "" {
				t.Fatal(rel, sum, err)
			}
			if tc == "interrupted" && !errors.Is(err, ErrInterrupted) {
				t.Fatal(err)
			}
		})
	}
}
