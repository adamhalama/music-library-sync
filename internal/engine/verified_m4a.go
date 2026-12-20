package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The MOV demuxer can decode a shortened file without reporting an error.
// Check the physical box boundaries and sample sizes independently of FFmpeg.
type m4aBox struct {
	kind       string
	start, end int64 // payload, excluding the header
}

func m4aBoxes(r io.ReaderAt, parent m4aBox) ([]m4aBox, error) {
	var boxes []m4aBox
	for off := parent.start; off < parent.end; {
		var h [8]byte
		if _, err := r.ReadAt(h[:], off); err != nil {
			return nil, err
		}
		size := int64(binary.BigEndian.Uint32(h[:4]))
		kind := string(h[4:])
		header := int64(8)
		// A terminal top-level mdat can extend to EOF. Its sample table
		// still has to account for every byte in the remaining payload.
		if size == 0 && parent.kind == "" && kind == "mdat" {
			size = parent.end - off
		}
		if size == 1 {
			if _, err := r.ReadAt(h[:], off+8); err != nil {
				return nil, err
			}
			size = int64(binary.BigEndian.Uint64(h[:]))
			header = 16
		}
		if size < header || size > parent.end-off || len(boxes) >= 1024 {
			return nil, errors.New("invalid M4A box bounds")
		}
		boxes = append(boxes, m4aBox{kind, off + header, off + size})
		off += size
	}
	return boxes, nil
}

func m4aChild(r io.ReaderAt, parent m4aBox, path ...string) (m4aBox, error) {
	for _, kind := range path {
		boxes, err := m4aBoxes(r, parent)
		if err != nil {
			return m4aBox{}, err
		}
		var found m4aBox
		for _, b := range boxes {
			if b.kind == kind {
				if found.kind != "" {
					return m4aBox{}, fmt.Errorf("duplicate M4A box %s", kind)
				}
				found = b
			}
		}
		if found.kind == "" {
			return m4aBox{}, fmt.Errorf("missing M4A box %s", kind)
		}
		parent = found
	}
	return parent, nil
}

func inspectM4AContainer(r io.ReaderAt, size int64) (uint32, error) {
	boxes, err := m4aBoxes(r, m4aBox{end: size})
	if err != nil {
		return 0, err
	}
	var moov m4aBox
	var mediaBytes int64
	for i, b := range boxes {
		switch b.kind {
		case "ftyp":
			if i != 0 || b.end-b.start < 8 || (b.end-b.start)%4 != 0 {
				return 0, errors.New("invalid M4A brand box")
			}
		case "moov":
			if moov.kind != "" {
				return 0, errors.New("duplicate M4A movie")
			}
			moov = b
		case "mdat":
			if mediaBytes != 0 || b.start == b.end {
				return 0, errors.New("expected a single M4A media payload")
			}
			mediaBytes = b.end - b.start
		case "free", "skip", "wide":
		default:
			return 0, errors.New("unsupported M4A layout")
		}
	}
	if len(boxes) == 0 || boxes[0].kind != "ftyp" || moov.kind == "" || mediaBytes == 0 {
		return 0, errors.New("incomplete M4A container")
	}
	minf, err := m4aChild(r, moov, "trak", "mdia", "minf")
	if err != nil {
		return 0, err
	}
	// A single self-contained URL entry is the only supported data reference.
	ref, err := m4aChild(r, minf, "dinf", "dref")
	var entry [20]byte
	if err != nil || ref.end-ref.start != int64(len(entry)) {
		return 0, errors.New("unsupported M4A data reference")
	}
	if _, err := r.ReadAt(entry[:], ref.start); err != nil {
		return 0, err
	}
	if binary.BigEndian.Uint32(entry[:4]) != 0 || binary.BigEndian.Uint32(entry[4:8]) != 1 ||
		binary.BigEndian.Uint32(entry[8:12]) != 12 || string(entry[12:16]) != "url " || binary.BigEndian.Uint32(entry[16:]) != 1 {
		return 0, errors.New("external M4A data reference")
	}
	table, err := m4aChild(r, minf, "stbl", "stsz")
	if err != nil {
		return 0, err
	}
	length := table.end - table.start
	if length < 12 || length > 4<<20 {
		return 0, errors.New("invalid AAC sample table")
	}
	data := make([]byte, length)
	if _, err := r.ReadAt(data, table.start); err != nil {
		return 0, err
	}
	fixed, count := binary.BigEndian.Uint32(data[4:8]), binary.BigEndian.Uint32(data[8:12])
	total := uint64(fixed) * uint64(count)
	if fixed == 0 {
		if length != 12+4*int64(count) {
			return 0, errors.New("incomplete AAC sample table")
		}
		for data = data[12:]; len(data) > 0; data = data[4:] {
			n := binary.BigEndian.Uint32(data)
			if n == 0 {
				return 0, errors.New("empty AAC sample")
			}
			total += uint64(n)
		}
	} else if length != 12 {
		return 0, errors.New("invalid fixed AAC sample table")
	}
	if total != uint64(mediaBytes) {
		return 0, errors.New("AAC samples do not cover the media payload")
	}
	return count, nil
}

type m4aProbeResult struct {
	Format struct {
		Duration string
		Tags     struct {
			MajorBrand string `json:"major_brand"`
		}
	}
	Streams []struct {
		Type        string `json:"codec_type"`
		Codec       string `json:"codec_name"`
		Tag         string `json:"codec_tag_string"`
		Duration    string
		Frames      uint32 `json:"nb_frames,string"`
		Packets     uint32 `json:"nb_read_packets,string"`
		Disposition struct {
			Cover int `json:"attached_pic"`
		}
	}
}

func verifyLikesM4A(ctx context.Context, stage downloadStage, rel string, duration time.Duration) (VerifiedMedia, error) {
	var empty VerifiedMedia
	if !strings.EqualFold(filepath.Ext(rel), ".m4a") || duration <= 0 || duration > SoundCloudMaxTrackSeconds*time.Second {
		return empty, errors.New("invalid M4A input")
	}
	path, err := stage.regularPath(rel)
	if err != nil {
		return empty, err
	}
	f, err := os.Open(path)
	if err != nil {
		return empty, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return empty, errors.New("invalid M4A file")
	}
	count, err := inspectM4AContainer(f, before.Size())
	if err != nil {
		return empty, err
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// Count every coded packet, including encoder priming hidden by edit lists.
	input := []string{"-protocol_whitelist", "file", "-f", "mov", "-enable_drefs", "0", "-use_absolute_path", "0"}
	args := append([]string{"-v", "error", "-ignore_editlist", "1", "-count_packets", "-show_entries", "format=duration:format_tags=major_brand:stream=codec_type,codec_name,codec_tag_string,duration,nb_frames,nb_read_packets:stream_disposition=attached_pic", "-of", "json"}, input...)
	var probe m4aProbeResult
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "ffprobe", append(args, "-i", path)...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() != 0 || json.Unmarshal(out, &probe) != nil {
		return empty, errors.New("invalid M4A metadata")
	}
	switch probe.Format.Tags.MajorBrand {
	case "M4A ", "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "mp41", "mp42":
	default:
		return empty, errors.New("unsupported M4A brand")
	}
	var audioDuration time.Duration
	for _, st := range probe.Streams {
		if st.Type == "video" && st.Disposition.Cover == 1 && st.Packets == 1 && (st.Codec == "mjpeg" || st.Codec == "png") {
			continue
		}
		if audioDuration != 0 || st.Type != "audio" || st.Codec != "aac" || st.Tag != "mp4a" || st.Frames != count || st.Packets != count {
			return empty, errors.New("expected one complete AAC stream")
		}
		audioDuration, err = parseProbeDuration(st.Duration)
		if err != nil {
			return empty, err
		}
	}
	formatDur, err := parseProbeDuration(probe.Format.Duration)
	if err != nil || audioDuration == 0 || len(probe.Streams) > 2 || (formatDur-audioDuration).Abs() > 250*time.Millisecond {
		return empty, errors.New("inconsistent M4A timing")
	}

	// Decode the actual presentation including edits, then compare it with
	// both the coded duration and the independent provider duration.
	args = append([]string{"-nostdin", "-v", "error", "-xerror", "-err_detect", "explode"}, input...)
	cmd = exec.CommandContext(ctx, "ffmpeg", append(args, "-i", path, "-map", "0:a:0", "-ac", "1", "-ar", "8000", "-f", "s16le", "-")...)
	var samples pcmBytes
	cmd.Stdout = &samples
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stderr.Len() != 0 || samples == 0 {
		return empty, errors.New("incomplete AAC decode")
	}
	decoded := samples.duration()
	if (decoded-audioDuration).Abs() > 500*time.Millisecond || (decoded-duration).Abs() > spotifyMigrationDurationTolerance || (formatDur-duration).Abs() > spotifyMigrationDurationTolerance {
		return empty, errors.New("M4A duration mismatch")
	}
	sum, err := hashVerifiedStageFile(path, rel)
	if err != nil {
		return empty, err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return empty, errors.New("M4A changed during verification")
	}
	return VerifiedMedia{Path: rel, Size: after.Size(), SHA256: sum}, nil
}

func parseProbeDuration(raw string) (time.Duration, error) {
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(seconds > 0 && seconds < SoundCloudMaxTrackSeconds+5) {
		return 0, errors.New("invalid M4A duration")
	}
	return time.Duration(seconds * float64(time.Second)), nil
}
