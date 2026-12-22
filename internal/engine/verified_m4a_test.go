package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func requireFFmpegTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
}

func runFFmpegTest(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error", "-y"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v failed: %v\n%s", args, err, out)
	}
}

func writeTestCoverImage(t *testing.T, dir, name string, format string) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 8), G: uint8(y * 8), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	switch format {
	case "jpeg":
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
			t.Fatalf("encode jpeg cover: %v", err)
		}
	case "png":
		if err := png.Encode(&buf, img); err != nil {
			t.Fatalf("encode png cover: %v", err)
		}
	default:
		t.Fatalf("unsupported test cover format %q", format)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write cover %s: %v", name, err)
	}
	return p
}

func generateAACM4A(t *testing.T, outPath string, durationSec string, coverPath string, faststart bool, metadata map[string]string, extraArgs ...string) {
	t.Helper()
	args := []string{
		"-f", "lavfi",
		"-i", "sine=frequency=440:sample_rate=44100:duration=" + durationSec,
	}
	if coverPath != "" {
		args = append(args, "-i", coverPath, "-map", "0:a:0", "-map", "1:v:0", "-c:v", "copy", "-disposition:v:0", "attached_pic")
	} else {
		args = append(args, "-map", "0:a:0")
	}
	args = append(args, "-c:a", "aac", "-b:a", "128k")
	if faststart {
		args = append(args, "-movflags", "+faststart")
	}
	for k, v := range metadata {
		args = append(args, "-metadata", k+"="+v)
	}
	args = append(args, extraArgs...)
	args = append(args, outPath)
	runFFmpegTest(t, args...)
}

func audioPacketOffsets(t *testing.T, path string) []int64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "packet=pos", "-of", "default=nw=1:nk=1", path).Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) < 10 {
		t.Fatalf("read packet offsets for %s: %v (%d packets)", path, err, len(fields))
	}
	offsets := make([]int64, len(fields))
	for i, field := range fields {
		pos, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			t.Fatalf("parse packet offset %q: %v", field, err)
		}
		offsets[i] = pos
	}
	return offsets
}

func makeBox(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func findTopBox(t *testing.T, data []byte, target string) (offset, size int) {
	t.Helper()
	off := 0
	for off+8 <= len(data) {
		sz := int(binary.BigEndian.Uint32(data[off : off+4]))
		bt := string(data[off+4 : off+8])
		if sz < 8 || off+sz > len(data) {
			t.Fatalf("invalid box while searching for %q at offset %d", target, off)
		}
		if bt == target {
			return off, sz
		}
		off += sz
	}
	t.Fatalf("top-level box %q not found", target)
	return 0, 0
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestVerifyLikesM4AValidVariantsAndBytePreservation(t *testing.T) {
	requireFFmpegTools(t)

	ctx := context.Background()
	assetsDir := t.TempDir()
	jpgCover := writeTestCoverImage(t, assetsDir, "cover.jpg", "jpeg")

	stage := downloadStage{dir: t.TempDir()}

	t.Run("normal_with_tags_and_jpeg_cover", func(t *testing.T) {
		const rel = "normal_tags_cover.m4a"
		p := filepath.Join(stage.dir, rel)
		generateAACM4A(t, p, "5.000", jpgCover, false, map[string]string{
			"title":   "Café Track — Live",
			"artist":  "DJ Ångström",
			"album":   "SoundCloud Likes",
			"comment": "https://soundcloud.com/example/track",
		})
		beforeBytes, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		beforeStat, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}

		got, err := verifyLikesM4A(ctx, stage, rel, 5*time.Second)
		if err != nil {
			t.Fatalf("verifyLikesM4A rejected valid normal M4A: %v", err)
		}
		if got.Path != rel || got.Size != int64(len(beforeBytes)) || got.SHA256 != sha256HexBytes(beforeBytes) {
			t.Fatalf("unexpected VerifiedMedia identity: %+v", got)
		}
		afterBytes, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		afterStat, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(beforeBytes, afterBytes) || !beforeStat.ModTime().Equal(afterStat.ModTime()) {
			t.Fatal("verifyLikesM4A modified the staged M4A file")
		}
	})

	t.Run("png_cover", func(t *testing.T) {
		cover := writeTestCoverImage(t, assetsDir, "cover.png", "png")
		generateAACM4A(t, filepath.Join(stage.dir, "png.m4a"), "4", cover, true, nil)
		if _, err := verifyLikesM4A(ctx, stage, "png.m4a", 4*time.Second); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("audio_only_without_cover_or_custom_tags", func(t *testing.T) {
		const rel = "audio_only.m4a"
		p := filepath.Join(stage.dir, rel)
		generateAACM4A(t, p, "4.000", "", false, nil)
		if _, err := verifyLikesM4A(ctx, stage, rel, 4*time.Second); err != nil {
			t.Fatalf("verifyLikesM4A rejected valid audio-only M4A: %v", err)
		}
	})

	t.Run("remuxed_adts_isom_brand", func(t *testing.T) {
		rawAAC := filepath.Join(assetsDir, "stream.aac")
		runFFmpegTest(t, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=4", "-c:a", "aac", "-b:a", "128k", "-f", "adts", rawAAC)
		const rel = "remuxed_hls.m4a"
		p := filepath.Join(stage.dir, rel)
		runFFmpegTest(t, "-i", rawAAC, "-c:a", "copy", "-bsf:a", "aac_adtstoasc", "-f", "mp4", p)
		if _, err := verifyLikesM4A(ctx, stage, rel, 4*time.Second); err != nil {
			t.Fatalf("verifyLikesM4A rejected valid remuxed isom M4A: %v", err)
		}
	})

}

func TestVerifyLikesM4ARejectsTruncation(t *testing.T) {
	requireFFmpegTools(t)

	ctx := context.Background()
	assetsDir := t.TempDir()
	jpgCover := writeTestCoverImage(t, assetsDir, "cover.jpg", "jpeg")

	normalSrc := filepath.Join(assetsDir, "normal.m4a")
	generateAACM4A(t, normalSrc, "6.000", jpgCover, false, map[string]string{"title": "Normal", "artist": "Art"})
	normalData, err := os.ReadFile(normalSrc)
	if err != nil {
		t.Fatal(err)
	}

	fastSrc := filepath.Join(assetsDir, "faststart.m4a")
	generateAACM4A(t, fastSrc, "6.000", jpgCover, true, map[string]string{"title": "Fast", "artist": "Art"})
	fastData, err := os.ReadFile(fastSrc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyLikesM4A(ctx, downloadStage{dir: assetsDir}, "normal.m4a", 30*time.Second); err == nil {
		t.Fatal("accepted wrong provider duration")
	}
	corrupt := bytes.Clone(fastData)
	mdat, sz := findTopBox(t, corrupt, "mdat")
	clear(corrupt[mdat+sz/2 : mdat+sz/2+1024])
	complete := bytes.Clone(fastData)
	clear(complete[mdat : mdat+4])
	if err := os.WriteFile(filepath.Join(assetsDir, "terminal.m4a"), complete, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyLikesM4A(ctx, downloadStage{dir: assetsDir}, "terminal.m4a", 6*time.Second); err != nil {
		t.Errorf("valid terminal mdat: %v", err)
	}
	external := bytes.Clone(fastData)
	ref := bytes.Index(external, []byte("url "))
	if ref < 0 {
		t.Fatal("missing data reference")
	}
	external[ref+7] = 0
	fastPackets := audioPacketOffsets(t, fastSrc)

	// Build a faststart file truncated cleanly at a frame boundary WITH mdat's
	// box size rewritten to match EOF so only sample-table and packet-count
	// completeness checks can catch it.
	cutOffset := int(fastPackets[len(fastPackets)-1])
	patchedFast := append([]byte(nil), fastData[:cutOffset]...)
	mdatOff, _ := findTopBox(t, fastData, "mdat")
	binary.BigEndian.PutUint32(patchedFast[mdatOff:mdatOff+4], uint32(len(patchedFast)-mdatOff))

	// Build a faststart file with mdat size=0 (indeterminate EOF box) truncated at a frame boundary.
	zeroSizeMdat := append([]byte(nil), fastData[:cutOffset]...)
	binary.BigEndian.PutUint32(zeroSizeMdat[mdatOff:mdatOff+4], 0)

	// Build intact files with trailing free boxes, then truncate the trailing box.
	trailingFree := makeBox("free", bytes.Repeat([]byte{0}, 40))
	normalWithFree := append(append([]byte(nil), normalData...), trailingFree...)
	fastWithFree := append(append([]byte(nil), fastData...), trailingFree...)

	moovOff, _ := findTopBox(t, normalData, "moov")

	cases := []struct {
		name string
		data []byte
	}{
		{"corrupt AAC", corrupt}, {"external reference", external},
		{"faststart_frame_aligned_minus_1_frame", fastData[:fastPackets[len(fastPackets)-1]]},
		{"faststart_frame_aligned_minus_5_frames", fastData[:fastPackets[len(fastPackets)-5]]},
		{"faststart_frame_aligned_mid_track", fastData[:fastPackets[len(fastPackets)/2]]},
		{"faststart_frame_aligned_with_patched_mdat_size", patchedFast},
		{"faststart_frame_aligned_with_zero_mdat_size", zeroSizeMdat},
		{"faststart_mid_frame_minus_1_byte", fastData[:len(fastData)-1]},
		{"faststart_mid_frame_minus_50_bytes", fastData[:len(fastData)-50]},
		{"normal_truncated_moov_minus_1_byte", normalData[:len(normalData)-1]},
		{"normal_truncated_moov_half", normalData[:moovOff+(len(normalData)-moovOff)/2]},
		{"normal_missing_moov", normalData[:moovOff]},
		{"normal_trailing_free_minus_1_byte", normalWithFree[:len(normalWithFree)-1]},
		{"normal_trailing_free_truncated_header", normalWithFree[:len(normalData)+4]},
		{"faststart_trailing_free_minus_1_byte", fastWithFree[:len(fastWithFree)-1]},
		{"faststart_trailing_free_minus_20_bytes", fastWithFree[:len(fastWithFree)-20]},
		{"normal_trailing_garbage_1_byte", append(append([]byte(nil), normalData...), 0x00)},
		{"faststart_trailing_garbage_12_bytes", append(append([]byte(nil), fastData...), []byte("trailingdata")...)},
	}

	stage := downloadStage{dir: t.TempDir()}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const rel = "candidate.m4a"
			if err := os.WriteFile(filepath.Join(stage.dir, rel), tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := verifyLikesM4A(ctx, stage, rel, 6*time.Second); err == nil {
				t.Fatalf("accepted truncated/malformed M4A (%s)", tc.name)
			}
		})
	}
}

func TestVerifyLikesM4ARejectsWrongFormats(t *testing.T) {
	requireFFmpegTools(t)
	stage := downloadStage{dir: t.TempDir()}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"raw_aac", []string{"-c:a", "aac", "-f", "adts"}},
		{"quicktime", []string{"-c:a", "aac", "-f", "mov"}},
		{"alac", []string{"-c:a", "alac"}},
		{"fragmented", []string{"-c:a", "aac", "-movflags", "+frag_keyframe+empty_moov", "-f", "mp4"}},
		{"video", []string{"-f", "lavfi", "-i", "color=c=black:s=64x64:d=3:r=10", "-map", "0:a", "-map", "1:v", "-c:a", "aac", "-c:v", "mpeg4", "-f", "mp4"}},
		{"two_audio_streams", []string{"-map", "0:a", "-map", "0:a", "-c:a", "aac", "-f", "mp4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-f", "lavfi", "-i", "sine=duration=3"}, tc.args...)
			runFFmpegTest(t, append(args, filepath.Join(stage.dir, "wrong.m4a"))...)
			if _, err := verifyLikesM4A(context.Background(), stage, "wrong.m4a", 3*time.Second); err == nil {
				t.Fatal("accepted unsupported media")
			}
		})
	}
}
