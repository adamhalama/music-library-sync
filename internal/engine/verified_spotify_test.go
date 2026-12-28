package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestVerifyRecordingRejectsFrameAlignedTruncatedMP3(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	ctx := context.Background()
	stage := downloadStage{dir: t.TempDir()}
	const id, isrc = "0123456789ABCDEFGHIJK0", "USABC2600000"

	generate := func(name string, extra ...string) ([]byte, []int64) {
		t.Helper()
		path := filepath.Join(stage.dir, name)
		args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=44100:duration=10.005", "-metadata", "ISRC=" + isrc}
		args = append(args, extra...)
		args = append(args, path)
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("generate %s: %v %s", name, err, out)
		}
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=pos", "-of", "default=nw=1:nk=1", path).Output()
		fields := strings.Fields(string(out))
		if err != nil || len(fields) < 310 {
			t.Fatalf("read %s packet offsets: %v (%d packets)", name, err, len(fields))
		}
		positions := make([]int64, len(fields))
		for i, field := range fields {
			pos, err := strconv.ParseInt(field, 10, 64)
			if err != nil {
				t.Fatalf("parse %s packet offset %q: %v", name, field, err)
			}
			positions[i] = pos
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return data, positions
	}

	verify := func(name string, duration time.Duration) error {
		_, err := verifyRecording(ctx, stage, name, id, isrc, duration)
		return err
	}

	xingData, xingPos := generate("xing.mp3")
	t.Run("complete_xing_within_tolerance", func(t *testing.T) {
		if err := verify("xing.mp3", 12*time.Second); err != nil {
			t.Fatalf("complete audio within Spotify duration tolerance: %v", err)
		}
	})

	headerlessData, headerlessPos := generate("headerless.mp3", "-write_xing", "0")

	for _, tc := range []struct {
		name   string
		data   []byte
		offset int64
	}{
		{"xing_cut_to_306_frames", xingData, xingPos[306]},
		{"xing_minus_five_frames", xingData, xingPos[len(xingPos)-5]},
		{"xing_minus_one_frame", xingData, xingPos[len(xingPos)-1]},
		{"headerless_cut_to_306_frames", headerlessData, headerlessPos[306]},
		{"headerless_minus_one_frame", headerlessData, headerlessPos[len(headerlessPos)-1]},
		// With two frames removed the decoded length rounds to exactly 10,005 ms.
		{"headerless_duration_collision", headerlessData, headerlessPos[len(headerlessPos)-2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.offset <= 0 || tc.offset >= int64(len(tc.data)) {
				t.Fatalf("invalid truncation offset %d for %d-byte file", tc.offset, len(tc.data))
			}
			const name = "truncated.mp3"
			if err := os.WriteFile(filepath.Join(stage.dir, name), tc.data[:tc.offset], 0o600); err != nil {
				t.Fatal(err)
			}
			if err := verify(name, 10005*time.Millisecond); err == nil {
				t.Fatal("accepted truncated MP3")
			}
		})
	}
}

func TestSpotifyScratchInventoryStillChecksEveryPath(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Song.mp3")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	cache := scratchInventories{}
	if ok, err := cache.exists(root, "Song.mp3"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if ok, err := cache.exists(root, "Song.mp3"); ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := os.Symlink("elsewhere", path); err != nil {
		t.Fatal(err)
	}
	if ok, err := cache.exists(root, "Song.mp3"); ok || err == nil {
		t.Fatal("symlink accepted", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "SONG.mp3"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := scratchPathExists(root, "Song.mp3"); ok || err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatal("stale publication check", err)
	}
}

func TestSpotifyScratchInventoryRejectsCollisions(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"Song.mp3", "SONG.mp3", "Other.mp3"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cache := scratchInventories{}
	if ok, err := cache.exists(root, "Other.mp3"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if files, err := os.ReadDir(root); err != nil {
		t.Fatal(err)
	} else if len(files) < 3 {
		t.Skip("case-insensitive filesystem")
	}
	for _, name := range []string{"Song.mp3", "SONG.mp3", "song.mp3"} {
		if ok, err := cache.exists(root, name); ok || err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatal(name, ok, err)
		}
	}
}
