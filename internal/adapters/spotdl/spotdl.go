package spotdl

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

type Adapter struct{}

func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Kind() string {
	return "spotdl"
}

func (a *Adapter) Binary() string {
	return resolveSpotDLBinary()
}

func (a *Adapter) MinVersion() string {
	return "4.0.0"
}

func (a *Adapter) RequiredEnv(source config.Source) []string {
	return nil
}

func (a *Adapter) Validate(source config.Source) error {
	if source.Type != config.SourceTypeSpotify {
		return fmt.Errorf("spotdl adapter only supports spotify sources")
	}
	if strings.TrimSpace(source.StateFile) == "" {
		return fmt.Errorf("state_file is required for spotify source")
	}
	return nil
}

func (a *Adapter) BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (engine.ExecSpec, error) {
	if err := config.ValidateDownloaderArgs(source); err != nil {
		return engine.ExecSpec{}, err
	}
	if err := validateSpotDLConfig(); err != nil {
		return engine.ExecSpec{}, err
	}
	targetDir, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return engine.ExecSpec{}, err
	}

	stateFilePath, err := config.ResolveStateFile(defaults.StateDir, source.StateFile)
	if err != nil {
		return engine.ExecSpec{}, err
	}

	args := []string{"sync"}
	displayArgs := []string{"sync"}
	if _, err := os.Stat(stateFilePath); err == nil {
		args = append(args, stateFilePath)
		displayArgs = append(displayArgs, stateFilePath)
	} else {
		args = append(args, source.URL, "--save-file", stateFilePath)
		displayArgs = append(displayArgs, sanitizeURL(source.URL), "--save-file", stateFilePath)
	}

	args = append(args,
		"--threads", strconv.Itoa(defaults.Threads),
		"--archive", defaults.ArchiveFile,
	)
	displayArgs = append(displayArgs,
		"--threads", strconv.Itoa(defaults.Threads),
		"--archive", defaults.ArchiveFile,
	)
	args = append(args, source.Adapter.ExtraArgs...)
	displayArgs = append(displayArgs, source.Adapter.ExtraArgs...)
	safeArgs := []string{"--sync-without-deleting", "--overwrite", "skip"}
	args = append(args, safeArgs...)
	displayArgs = append(displayArgs, safeArgs...)

	bin := a.Binary()
	return engine.ExecSpec{
		Bin:            bin,
		Args:           args,
		Dir:            targetDir,
		Timeout:        timeout,
		DisplayCommand: formatCommand(bin, displayArgs),
	}, nil
}

func formatCommand(bin string, args []string) string {
	parts := []string{bin}
	parts = append(parts, args...)
	return strings.Join(parts, " ")
}

func sanitizeURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func resolveSpotDLBinary() string {
	if override := strings.TrimSpace(os.Getenv("UDL_SPOTDL_BIN")); override != "" {
		return override
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "spotdl"
	}
	managed := filepath.Join(home, ".venvs", "udl-spotdl", "bin", "spotdl")
	info, err := os.Stat(managed)
	if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		return managed
	}

	return "spotdl"
}

// spotDL 4.4.3 auto-loads config.json when load_config is true. Keep its
// config and OAuth cache in place and reject settings that can write other files.
func validateSpotDLConfig() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".spotdl")
	if runtime.GOOS == "linux" {
		xdg := filepath.Join(home, ".config", "spotdl")
		if _, err := os.Stat(xdg); !errors.Is(err, os.ErrNotExist) {
			dir = xdg
		}
	}
	path := filepath.Join(dir, "config.json")
	payload, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read spotDL config %s: %w", path, err)
	}
	var settings struct {
		LoadConfig bool   `json:"load_config"`
		YTDLPArgs  string `json:"yt_dlp_args"`
		FFmpeg     string `json:"ffmpeg"`
		FFmpegArgs string `json:"ffmpeg_args"`
		SaveFile   string `json:"save_file"`
		SaveErrors string `json:"save_errors"`
		M3U        string `json:"m3u"`
	}
	if err := json.Unmarshal(payload, &settings); err != nil {
		return fmt.Errorf("read spotDL config %s: %w", path, err)
	}
	if !settings.LoadConfig {
		return nil
	}
	refuse := func(key string) error {
		return fmt.Errorf("spotDL config %s sets unsafe %s", path, key)
	}
	if flag := config.UnsafeSpotDLYTDLPFlag(settings.YTDLPArgs); flag != "" {
		return refuse(fmt.Sprintf("yt_dlp_args option %q", flag))
	}
	if settings.FFmpeg != "" && settings.FFmpeg != "ffmpeg" {
		return refuse("ffmpeg executable")
	}
	for _, entry := range []struct{ key, value string }{
		{"ffmpeg_args", settings.FFmpegArgs},
		{"save_file", settings.SaveFile},
		{"save_errors", settings.SaveErrors},
		{"m3u", settings.M3U},
	} {
		if entry.value != "" {
			return refuse(entry.key)
		}
	}
	// The CLI always overrides overwrite and sync_without_deleting.
	return nil
}
