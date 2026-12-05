package config

import (
	"fmt"
	"strings"
)

// ValidateDownloaderArgs reserves options that can bypass udl's file safeguards.
func ValidateDownloaderArgs(source Source) error {
	refuse := func(flag string) error {
		return fmt.Errorf("source %q cannot use downloader flag %q", source.ID, flag)
	}
	for i, arg := range source.Adapter.ExtraArgs {
		flag, value, hasValue := strings.Cut(strings.TrimSpace(arg), "=")
		switch source.Adapter.Kind {
		case "scdl", "scdl-freedl":
			switch flag {
			case "--overwrite", "--force-metadata", "--add-description", "--download-archive", "--path", "--":
				return refuse(flag)
			case "--yt-dlp-args":
				if !hasValue && i+1 < len(source.Adapter.ExtraArgs) {
					value = source.Adapter.ExtraArgs[i+1]
				}
				if unsafe := unsafeYTDLPFlag(value, true); unsafe != "" {
					return refuse(unsafe)
				}
			default:
				if unsafe := unsafeYTDLPFlag(arg, true); strings.HasPrefix(unsafe, "--") {
					return refuse(unsafe)
				}
			}
		case "spotdl":
			if len(flag) > 2 && strings.HasPrefix("--yt-dlp-args", flag) {
				if !hasValue && i+1 < len(source.Adapter.ExtraArgs) {
					value = source.Adapter.ExtraArgs[i+1]
				}
				if unsafe := UnsafeSpotDLYTDLPFlag(value); unsafe != "" {
					return refuse(unsafe)
				}
			}
			if len(flag) > 2 && strings.HasPrefix("--overwrite", flag) {
				if !hasValue && i+1 < len(source.Adapter.ExtraArgs) {
					value = source.Adapter.ExtraArgs[i+1]
				}
				if value != "skip" {
					return refuse(flag + " " + value)
				}
			}
			for _, managed := range []string{"--config", "--generate-config", "--ffmpeg", "--ffmpeg-args", "--save-file", "--m3u", "--archive", "--save-errors", "--cache-path", "--profile", "--download-ffmpeg", "--"} {
				if flag == managed || (len(flag) > 2 && strings.HasPrefix(managed, flag)) {
					return refuse(flag)
				}
			}
		case "deemix":
			normalized := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(flag))
			switch normalized {
			case "overwrite", "overwritefile", "executecommand", "config", "configdir", "configfolder", "settings", "":
				return refuse(flag)
			}
		}
	}
	return nil
}

func unsafeYTDLPFlag(args string, allowArchive bool) string {
	// scdl forwards this string through shlex. Removing quote and escape
	// markers lets us also recognize an option assembled from quoted pieces.
	normalized := strings.NewReplacer("'", "", "\"", "", "\\", "").Replace(args)
	for _, token := range strings.Fields(normalized) {
		flag, _, _ := strings.Cut(token, "=")
		if !allowArchive && len(flag) > 2 && strings.HasPrefix("--download-archive", flag) {
			return flag
		}
		switch flag {
		case "--no-overwrites", "--no-post-overwrites", "--no-exec", "--no-config-locations", "--no-plugin-dirs":
			continue
		case "--", "-P", "-a", "-ppa", "-ed", "-da", "-o":
			return flag
		}
		for _, unsafe := range []string{
			"--force-overwrites", "--yes-overwrites", "--no-force-overwrites", "--post-overwrites",
			"--exec", "--exec-before-download", "--config-locations", "--plugin-dirs",
			"--alias", "--preset-alias", "--use-postprocessor", "--postprocessor-args",
			"--downloader", "--downloader-args", "--external-downloader", "--external-downloader-args",
			"--ffmpeg-location", "--netrc-cmd", "--print-to-file", "--batch-file",
			"--paths", "--load-info-json", "--output", "--cookies", "--cache-dir",
		} {
			if len(flag) > 2 && strings.HasPrefix(unsafe, flag) {
				return flag
			}
		}
		for _, unsafe := range []string{"-P", "-a", "-ppa", "-o"} {
			if strings.HasPrefix(flag, unsafe) {
				// An attached value may contain credentials.
				return unsafe
			}
		}
	}
	return ""
}

// UnsafeSpotDLYTDLPFlag also reserves the archive path owned by spotDL.
func UnsafeSpotDLYTDLPFlag(args string) string {
	return unsafeYTDLPFlag(args, false)
}
