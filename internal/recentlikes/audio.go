package recentlikes

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// Original uploads can differ slightly from the length SoundCloud reports.
const durationTolerance = 3 * time.Second

var audioExtensions = map[string]string{
	"mp3": ".mp3", "flac": ".flac", "wav": ".wav", "aiff": ".aiff", "mov": ".m4a",
}

type decodedBytes int64

func (n *decodedBytes) Write(p []byte) (int, error) {
	*n += decodedBytes(len(p))
	return len(p), nil
}

// verifyAudio decodes the whole file, because a header can claim a length that
// the audio does not have. It returns the extension for the detected format.
func verifyAudio(ctx context.Context, path string, want time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// The whitelists stop a playlist or data reference from opening other files.
	input := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", "mp3,flac,wav,aiff,mov"}
	out, err := exec.CommandContext(ctx, "ffprobe", append(input,
		"-show_entries", "format=format_name:stream=codec_type,codec_name:stream_disposition=attached_pic", "-of", "json", "-i", path)...).Output()
	var probe struct {
		Format struct {
			Name string `json:"format_name"`
		} `json:"format"`
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Disposition struct {
				Cover int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
	}
	if err != nil || json.Unmarshal(out, &probe) != nil {
		return "", errors.New("the download is not supported audio")
	}
	format, _, _ := strings.Cut(probe.Format.Name, ",")
	ext, audio := audioExtensions[format], 0
	for _, s := range probe.Streams {
		switch {
		case s.Type == "audio" && (format != "mov" || s.Codec == "aac" || s.Codec == "alac"):
			audio++
		case s.Type == "video" && s.Disposition.Cover == 1:
		default:
			ext = ""
		}
	}
	if ext == "" || audio != 1 {
		return "", errors.New("the download is not supported audio")
	}
	var samples decodedBytes
	cmd := exec.CommandContext(ctx, "ffmpeg", append(append([]string{"-nostdin"}, input...),
		"-xerror", "-i", path, "-map", "0:a:0", "-ac", "1", "-ar", "8000", "-f", "s16le", "-")...)
	cmd.Stdout = &samples
	if err := cmd.Run(); err != nil {
		return "", errors.New("the downloaded audio is damaged")
	}
	if decoded := time.Duration(samples) * time.Second / 16000; samples == 0 || (decoded-want).Abs() > durationTolerance {
		return "", errors.New("the downloaded audio has the wrong length")
	}
	return ext, nil
}
