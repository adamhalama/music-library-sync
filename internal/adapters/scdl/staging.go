package scdl

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

func validateStageDir(stage string) error {
	if strings.ContainsAny(stage, "%$\r\n") {
		return fmt.Errorf("scdl staging path contains output template characters: %q", stage)
	}
	return nil
}

func stagedSCDLArgs(extra []string, stage, workDir string) ([]string, error) {
	var args []string
	explicitFormats := map[string]string{}
	for i := 0; i < len(extra); i++ {
		name, value, inline := strings.Cut(extra[i], "=")
		switch name {
		case "--name-format", "--playlist-name-format", "--min-size", "--max-size", "--auth-token":
			if !inline && i+1 < len(extra) {
				i++
				value = extra[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return nil, fmt.Errorf("scdl adapter.extra_args requires a value for %s", name)
			}
			if name == "--name-format" || name == "--playlist-name-format" {
				if !safeNameFormat(value) {
					return nil, fmt.Errorf("scdl staging requires a relative template for %s", name)
				}
				explicitFormats[name] = value
				continue
			}
			args = append(args, name, value)
		case "-a", "-f", "-C", "-t", "-p", "-r", "-c", "--force-metadata", "--addtimestamp", "--addtofile",
			"--debug", "--error", "--extract-artist", "--hide-progress", "--hidewarnings", "--no-playlist-folder",
			"--onlymp3", "--flac", "--no-album-tag", "--original-art", "--original-name", "--original-metadata",
			"--no-original", "--only-original", "--strict-playlist", "--no-playlist", "--add-description", "--opus":
			if inline {
				return nil, fmt.Errorf("scdl staging cannot safely use adapter.extra_args %q", name)
			}
			args = append(args, name)
		default:
			return nil, fmt.Errorf("scdl staging cannot safely use adapter.extra_args %q", name)
		}
	}
	configFormats, err := auth.SCDLNameFormats(workDir)
	if err != nil {
		return nil, err
	}
	args = append(args, "--path", stage)
	for _, format := range []struct {
		flag, key, fallback string
	}{
		// Defaults from the scdl 3.0.9 package's scdl.cfg.
		{"--name-format", "name_format", "[%(id)s] %(uploader)s - %(title)s.%(ext)s"},
		{"--playlist-name-format", "playlist_name_format", "%(playlist_index)s. %(uploader)s - %(title)s.%(ext)s"},
	} {
		value, explicit := explicitFormats[format.flag]
		if !explicit {
			if configured, ok := configFormats[format.flag]; ok {
				if !safeNameFormat(configured) {
					path, _ := auth.SCDLConfigPath(workDir)
					return nil, fmt.Errorf("%s: scdl staging requires a relative template for %s", path, format.key)
				}
				value = configured
			} else {
				value = format.fallback
			}
		}
		args = append(args, format.flag, value)
	}
	return args, nil
}

func safeNameFormat(value string) bool {
	slashPath := strings.ReplaceAll(value, "\\", "/")
	if strings.TrimSpace(value) == "" || strings.TrimSpace(value) == "-" || !filepath.IsLocal(value) || strings.HasPrefix(slashPath, "/") || strings.ContainsAny(value, "$~:\r\n") {
		return false
	}
	for _, part := range strings.Split(slashPath, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func stagedYTDLPArgs(raw, stage, archive string, breakOnExisting bool, selected []int) (string, error) {
	words, err := config.SplitArgumentWords(raw)
	if err != nil {
		return "", fmt.Errorf("invalid --yt-dlp-args for scdl staging: %w", err)
	}
	var kept []string
	playlistItems := ""
	for i := 0; i < len(words); i++ {
		name, value, inline := strings.Cut(words[i], "=")
		switch name {
		case "--download-archive", "--playlist-items", "--format", "-f", "--format-sort", "-S",
			"--audio-format", "--audio-quality", "--remux-video", "--recode-video",
			"--min-filesize", "--max-filesize", "--retries", "--fragment-retries",
			"--concurrent-fragments", "--limit-rate", "--sleep-interval", "--max-sleep-interval",
			"--sub-langs", "--sub-format", "--convert-subs", "--convert-thumbnails", "--match-filter", "--match-filters":
			if !inline && i+1 < len(words) {
				i++
				value = words[i]
			}
			if value == "" || strings.HasPrefix(value, "-") && name != "--playlist-items" {
				return "", fmt.Errorf("scdl staging requires a value for yt-dlp option %s", name)
			}
			switch name {
			case "--download-archive":
				// The engine resolved this path before starting the subprocess.
			case "--playlist-items":
				playlistItems = value
			default:
				kept = append(kept, name, value)
			}
		case "--break-on-existing", "--no-break-on-existing":
			if inline {
				return "", fmt.Errorf("scdl staging cannot safely use yt-dlp option %q", name)
			}
		case "--embed-thumbnail", "--no-embed-thumbnail", "--embed-metadata", "--no-embed-metadata",
			"--embed-subs", "--no-embed-subs", "--embed-chapters", "--embed-info-json",
			"--write-thumbnail", "--write-all-thumbnails", "--no-write-thumbnail", "--write-info-json",
			"--no-write-info-json", "--write-description", "--no-write-description", "--write-subs",
			"--write-auto-subs", "--write-playlist-metafiles", "--no-write-playlist-metafiles",
			"--extract-audio", "-x", "--no-overwrites", "--no-post-overwrites", "--ignore-config",
			"--no-progress", "--progress", "--quiet", "--no-warnings", "--abort-on-error", "--ignore-errors",
			"--restrict-filenames", "--no-mtime", "--no-playlist", "--yes-playlist", "--no-match-filter", "--no-match-filters":
			if inline {
				return "", fmt.Errorf("scdl staging cannot safely use yt-dlp option %q", name)
			}
			kept = append(kept, name)
		default:
			return "", fmt.Errorf("scdl staging cannot safely use yt-dlp option %q", name)
		}
	}
	if len(selected) > 0 {
		// Reuse the adapter's selection ordering and deduplication.
		kept = append(kept, strings.Fields(normalizeYTDLPPlaylistItems("", selected))...)
	} else if playlistItems != "" {
		kept = append(kept, "--playlist-items", playlistItems)
	}
	kept = append(kept, normalizeYTDLPBreakArgs("", breakOnExisting))
	kept = append(kept, "--download-archive", archive, "--ignore-config", "--no-overwrites",
		"--paths", "home:"+stage, "--paths", "temp:"+stage,
		"--compat-options", "filename-sanitization",
		"--print-to-file", "after_move:%(id)j\t%(filepath)j", filepath.Join(stage, engine.SCDLCompletedFile))
	for i, word := range kept {
		kept[i] = quoteYTDLPArg(word)
	}
	return strings.Join(kept, " "), nil
}
