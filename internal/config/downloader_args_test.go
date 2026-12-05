package config

import (
	"strings"
	"testing"
)

func TestValidateDownloaderFlags(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		args     []string
		rejected string
	}{
		{"scdl", []string{"--overwrite"}, "--overwrite"},
		{"scdl", []string{"--force-metadata"}, "--force-metadata"},
		{"scdl", []string{"--yt-dlp-args", "--force-overwrites"}, "--force-overwrites"},
		{"scdl", []string{"--yt-dlp-args=--yes-overwrites"}, "--yes-overwrites"},
		{"scdl", []string{"--yt-dlp-args", "--no-force-overwrites"}, "--no-force-overwrites"},
		{"scdl", []string{"--yt-dlp-args", "--post-overwrites"}, "--post-overwrites"},
		{"scdl", []string{"--yt-dlp-args", "--exec 'true'"}, "--exec"},
		{"scdl", []string{"--yt-dlp-args", "--exec-before-download 'true'"}, "--exec-before-download"},
		{"scdl", []string{"--yt-dlp-args", "--e'x'ec 'true'"}, "--exec"},
		{"scdl", []string{"--yt-dlp-args", "--netrc-cmd true"}, "--netrc-cmd"},
		{"scdl", []string{"--yt-dlp-args", "--config-locations settings"}, "--config-locations"},
		{"scdl", []string{"--yt-dlp-args", "--print-to-file title track.mp3"}, "--print-to-file"},
		{"scdl", []string{"--yt-dlp-args", "--use-postprocessor Plugin"}, "--use-postprocessor"},
		{"scdl", []string{"--yt-dlp-args", "--downloader executable"}, "--downloader"},
		{"scdl", []string{"--yt-dlp-args", "--alias custom --exec"}, "--alias"},
		{"scdl", []string{"--yt-dlp-args", "--password '-ofixture-secret'"}, "-o"},
		{"scdl", []string{"--yt-dlp-args", "--no-overwrites"}, ""},
		{"scdl-freedl", []string{"--yt-dlp-args", "--exec true"}, "--exec"},
		{"spotdl", []string{"--overwrite", "force"}, "--overwrite force"},
		{"spotdl", []string{"--overwrite=metadata"}, "--overwrite metadata"},
		{"spotdl", []string{"--overw", "force"}, "--overw force"},
		{"spotdl", []string{"--config"}, "--config"},
		{"spotdl", []string{"--ffmpeg-args", "-y"}, "--ffmpeg-args"},
		{"spotdl", []string{"--headless", "--print-errors"}, ""},
		{"spotdl", []string{"--overwrite", "skip"}, ""},
		{"deemix", []string{"--overwriteFile=y"}, "--overwriteFile"},
		{"deemix", []string{"--execute-command", "true"}, "--execute-command"},
		{"deemix", []string{"--config-folder", "external"}, "--config-folder"},
		{"deemix", []string{"--portable", "--bitrate", "flac"}, ""},
	} {
		t.Run(tc.kind+"/"+strings.Join(tc.args, " "), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Defaults.StateDir = t.TempDir()
			src := Source{ID: "test-source", Type: SourceTypeSoundCloud, StateFile: "test.state", TargetDir: t.TempDir(),
				URL: "https://soundcloud.com/test/likes", Adapter: AdapterSpec{Kind: tc.kind, ExtraArgs: tc.args}}
			if tc.kind == "spotdl" || tc.kind == "deemix" {
				src.Type, src.URL = SourceTypeSpotify, "https://open.spotify.com/playlist/example"
			}
			cfg.Sources = []Source{src}
			err := Validate(cfg)
			if err != nil && strings.Contains(err.Error(), "fixture-secret") {
				t.Fatal("validation exposed a credential value")
			}
			if tc.rejected == "" {
				if err != nil {
					t.Fatalf("allowed flag refused: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.rejected) || !strings.Contains(err.Error(), src.ID) {
				t.Fatalf("wanted named offending flag %s, got %v", tc.rejected, err)
			}
		})
	}
}
