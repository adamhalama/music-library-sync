package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type LoadOptions struct {
	ExplicitPath string
	WorkingDir   string
	Env          map[string]string
}

type fileConfig struct {
	Version     *yamlInteger         `yaml:"version"`
	Defaults    fileDefaults         `yaml:"defaults"`
	Sources     *[]fileSource        `yaml:"sources"`
	Rekordbox   *fileRekordboxConfig `yaml:"rekordbox"`
	LibrarySync *LibrarySyncConfig   `yaml:"library_sync"`
}

type fileDefaults struct {
	SCDL                  SCDLNames          `yaml:"scdl"`
	Deemix                fileDeemixSettings `yaml:"deemix"`
	StateDir              *string            `yaml:"state_dir"`
	ArchiveFile           *string            `yaml:"archive_file"`
	Threads               *int               `yaml:"threads"`
	ContinueOnError       *bool              `yaml:"continue_on_error"`
	CommandTimeoutSeconds *int               `yaml:"command_timeout_seconds"`
}

type fileSource struct {
	ID              string                `yaml:"id"`
	Type            SourceType            `yaml:"type"`
	Enabled         *bool                 `yaml:"enabled"`
	TargetDir       string                `yaml:"target_dir"`
	URL             string                `yaml:"url"`
	StateFile       string                `yaml:"state_file"`
	Sync            fileSyncPolicy        `yaml:"sync"`
	RekordboxImport RekordboxImportPolicy `yaml:"rekordbox_import"`
	Adapter         fileAdapterSpec       `yaml:"adapter"`
}

type fileSyncPolicy struct {
	BreakOnExisting *bool  `yaml:"break_on_existing"`
	AskOnExisting   *bool  `yaml:"ask_on_existing"`
	LocalIndexCache *bool  `yaml:"local_index_cache"`
	AppendOnly      bool   `yaml:"append_only"`
	DownloadOrder   string `yaml:"download_order"`
}

// yaml.v3 otherwise truncates a floating point scalar assigned to an int.
type yamlInteger int

func (v *yamlInteger) UnmarshalYAML(node *yaml.Node) error {
	if node.ShortTag() != "!!int" {
		return fmt.Errorf("line %d: expected an integer", node.Line)
	}
	return node.Decode((*int)(v))
}

type fileDeemixSettings struct {
	BitrateKbps *yamlInteger `yaml:"bitrate_kbps"`
}

type fileAdapterSpec struct {
	SCDLNames          `yaml:",inline"`
	fileDeemixSettings `yaml:",inline"`
	Kind               string   `yaml:"kind"`
	ExtraArgs          []string `yaml:"extra_args"`
	MinVersion         string   `yaml:"min_version"`
}

type fileRekordboxConfig struct {
	DBDir        string                        `yaml:"db_dir"`
	PythonBin    string                        `yaml:"python_bin"`
	PythonPath   string                        `yaml:"python_path"`
	BackupDir    string                        `yaml:"backup_dir"`
	Analysis     fileRekordboxAnalysisConf     `yaml:"analysis"`
	PlaylistSync fileRekordboxPlaylistSyncConf `yaml:"playlist_sync"`
}

type fileRekordboxAnalysisConf struct {
	BPMMin *float64 `yaml:"bpm_min"`
	BPMMax *float64 `yaml:"bpm_max"`
}

type fileRekordboxPlaylistSyncConf struct {
	Jobs []fileRekordboxPlaylistSyncJob `yaml:"jobs"`
}

type fileRekordboxPlaylistSyncJob struct {
	ID                  string `yaml:"id"`
	MusicPlaylist       string `yaml:"music_playlist"`
	MusicPlaylistID     string `yaml:"music_playlist_id"`
	RekordboxPlaylist   string `yaml:"rekordbox_playlist"`
	RekordboxPlaylistID string `yaml:"rekordbox_playlist_id"`
	Mode                string `yaml:"mode"`
	CreatePlaylist      *bool  `yaml:"create_playlist"`
}

func Load(opts LoadOptions) (Config, error) {
	cfg := DefaultConfig()

	path, err := SelectPath(opts.ExplicitPath, opts.WorkingDir)
	if err != nil {
		return Config{}, err
	}
	if err := mergeFile(&cfg, path, strings.TrimSpace(opts.ExplicitPath) != ""); err != nil {
		return Config{}, err
	}
	env := opts.Env
	if env == nil {
		env = osEnvMap()
	}

	if err := applyEnvOverrides(&cfg, env); err != nil {
		return Config{}, err
	}

	normalize(&cfg)
	return cfg, nil
}

func mergeFile(cfg *Config, path string, required bool) error {
	payload, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !required {
			return nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("config file does not exist: %s", path)
		}
		return fmt.Errorf("read config file %s: %w", path, err)
	}

	fc, err := parseFileConfig(payload, path)
	if err != nil {
		return err
	}
	applyFileConfig(cfg, fc)

	return nil
}

func parseFileConfig(payload []byte, path string) (fileConfig, error) {
	var fc fileConfig
	decoder := yaml.NewDecoder(bytes.NewReader(payload))
	decoder.KnownFields(true)
	if err := decoder.Decode(&fc); err != nil {
		return fileConfig{}, fmt.Errorf("parse config file %s: %w", path, err)
	}
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return fileConfig{}, fmt.Errorf("parse config file %s: expected exactly one YAML document", path)
	}
	return fc, nil
}

func applyFileConfig(cfg *Config, fc fileConfig) {
	cfg.Defaults.SCDL = fc.Defaults.SCDL
	cfg.Defaults.Deemix.BitrateKbps = (*int)(fc.Defaults.Deemix.BitrateKbps)
	if fc.LibrarySync != nil {
		cfg.LibrarySync = fc.LibrarySync
	}
	if fc.Version != nil {
		cfg.Version = int(*fc.Version)
	}
	if fc.Defaults.StateDir != nil {
		cfg.Defaults.StateDir = strings.TrimSpace(*fc.Defaults.StateDir)
	}
	if fc.Defaults.ArchiveFile != nil {
		cfg.Defaults.ArchiveFile = strings.TrimSpace(*fc.Defaults.ArchiveFile)
	}
	if fc.Defaults.Threads != nil {
		cfg.Defaults.Threads = *fc.Defaults.Threads
	}
	if fc.Defaults.ContinueOnError != nil {
		cfg.Defaults.ContinueOnError = *fc.Defaults.ContinueOnError
	}
	if fc.Defaults.CommandTimeoutSeconds != nil {
		cfg.Defaults.CommandTimeoutSeconds = *fc.Defaults.CommandTimeoutSeconds
	}

	if fc.Sources != nil {
		cfg.Sources = make([]Source, 0, len(*fc.Sources))
		for _, fs := range *fc.Sources {
			enabled := true
			if fs.Enabled != nil {
				enabled = *fs.Enabled
			}

			source := Source{
				ID:        strings.TrimSpace(fs.ID),
				Type:      fs.Type,
				Enabled:   enabled,
				TargetDir: strings.TrimSpace(fs.TargetDir),
				URL:       strings.TrimSpace(fs.URL),
				StateFile: strings.TrimSpace(fs.StateFile),
				Sync: SyncPolicy{
					BreakOnExisting: copyBoolPtr(fs.Sync.BreakOnExisting),
					AskOnExisting:   copyBoolPtr(fs.Sync.AskOnExisting),
					LocalIndexCache: copyBoolPtr(fs.Sync.LocalIndexCache),
					AppendOnly:      fs.Sync.AppendOnly,
					DownloadOrder:   strings.TrimSpace(fs.Sync.DownloadOrder),
				},
				RekordboxImport: RekordboxImportPolicy{NewOnly: copyBoolPtr(fs.RekordboxImport.NewOnly)},
				Adapter: AdapterSpec{
					SCDLNames:      fs.Adapter.SCDLNames,
					DeemixSettings: DeemixSettings{BitrateKbps: (*int)(fs.Adapter.BitrateKbps)},
					Kind:           strings.TrimSpace(fs.Adapter.Kind),
					ExtraArgs:      append([]string{}, fs.Adapter.ExtraArgs...),
					MinVersion:     strings.TrimSpace(fs.Adapter.MinVersion),
				},
			}
			cfg.Sources = append(cfg.Sources, source)
		}
	}

	if fc.Rekordbox != nil {
		rb := &RekordboxConfig{
			DBDir:      strings.TrimSpace(fc.Rekordbox.DBDir),
			PythonBin:  strings.TrimSpace(fc.Rekordbox.PythonBin),
			PythonPath: strings.TrimSpace(fc.Rekordbox.PythonPath),
			BackupDir:  strings.TrimSpace(fc.Rekordbox.BackupDir),
		}
		rb.Analysis.BPMMin = fc.Rekordbox.Analysis.BPMMin
		rb.Analysis.BPMMax = fc.Rekordbox.Analysis.BPMMax
		if len(fc.Rekordbox.PlaylistSync.Jobs) > 0 {
			rb.PlaylistSync.Jobs = make([]RekordboxPlaylistSyncJob, 0, len(fc.Rekordbox.PlaylistSync.Jobs))
			for _, fj := range fc.Rekordbox.PlaylistSync.Jobs {
				rb.PlaylistSync.Jobs = append(rb.PlaylistSync.Jobs, RekordboxPlaylistSyncJob{
					ID:                  strings.TrimSpace(fj.ID),
					MusicPlaylist:       strings.TrimSpace(fj.MusicPlaylist),
					MusicPlaylistID:     strings.TrimSpace(fj.MusicPlaylistID),
					RekordboxPlaylist:   strings.TrimSpace(fj.RekordboxPlaylist),
					RekordboxPlaylistID: strings.TrimSpace(fj.RekordboxPlaylistID),
					Mode:                strings.TrimSpace(fj.Mode),
					CreatePlaylist:      copyBoolPtr(fj.CreatePlaylist),
				})
			}
		}
		cfg.Rekordbox = rb
	}
}

func applyEnvOverrides(cfg *Config, env map[string]string) error {
	if value := strings.TrimSpace(env["UDL_STATE_DIR"]); value != "" {
		cfg.Defaults.StateDir = value
	}
	if value := strings.TrimSpace(env["UDL_ARCHIVE_FILE"]); value != "" {
		cfg.Defaults.ArchiveFile = value
	}
	if value := strings.TrimSpace(env["UDL_THREADS"]); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid UDL_THREADS value %q: %w", value, err)
		}
		cfg.Defaults.Threads = parsed
	}
	if value := strings.TrimSpace(env["UDL_CONTINUE_ON_ERROR"]); value != "" {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid UDL_CONTINUE_ON_ERROR value %q: %w", value, err)
		}
		cfg.Defaults.ContinueOnError = parsed
	}
	if value := strings.TrimSpace(env["UDL_COMMAND_TIMEOUT_SECONDS"]); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid UDL_COMMAND_TIMEOUT_SECONDS value %q: %w", value, err)
		}
		cfg.Defaults.CommandTimeoutSeconds = parsed
	}
	if value := strings.TrimSpace(env["UDL_REKORDBOX_DB_DIR"]); value != "" {
		ensureRekordboxConfig(cfg).DBDir = value
	}
	if value := strings.TrimSpace(env["UDL_REKORDBOX_PYTHON_BIN"]); value != "" {
		ensureRekordboxConfig(cfg).PythonBin = value
	}
	if value := strings.TrimSpace(env["UDL_REKORDBOX_PYTHONPATH"]); value != "" {
		ensureRekordboxConfig(cfg).PythonPath = value
	}
	if value := strings.TrimSpace(env["UDL_REKORDBOX_BACKUP_DIR"]); value != "" {
		ensureRekordboxConfig(cfg).BackupDir = value
	}
	return nil
}

func normalize(cfg *Config) {
	if cfg.Version == 2 && cfg.Defaults.Deemix.BitrateKbps == nil {
		bitrate := DefaultDeemixBitrate
		cfg.Defaults.Deemix.BitrateKbps = &bitrate
	}
	for i := range cfg.Sources {
		if strings.TrimSpace(cfg.Sources[i].Adapter.Kind) == "" {
			cfg.Sources[i].Adapter.Kind = defaultAdapterKind(cfg.Sources[i].Type)
		}
		if cfg.Sources[i].Type == SourceTypeSpotify && strings.TrimSpace(cfg.Sources[i].StateFile) == "" && cfg.Sources[i].ID != "" {
			cfg.Sources[i].StateFile = cfg.Sources[i].ID + ".sync.spotify"
		}
		if cfg.Sources[i].Type == SourceTypeSoundCloud && strings.TrimSpace(cfg.Sources[i].StateFile) == "" && cfg.Sources[i].ID != "" {
			cfg.Sources[i].StateFile = cfg.Sources[i].ID + ".sync.scdl"
		}
		if cfg.Sources[i].Type == SourceTypeSoundCloud {
			if cfg.Sources[i].Sync.BreakOnExisting == nil {
				cfg.Sources[i].Sync.BreakOnExisting = boolPtr(true)
			}
			if cfg.Sources[i].Sync.AskOnExisting == nil {
				cfg.Sources[i].Sync.AskOnExisting = boolPtr(false)
			}
			if cfg.Sources[i].Sync.LocalIndexCache == nil {
				cfg.Sources[i].Sync.LocalIndexCache = boolPtr(false)
			}
		}
	}
}

func ensureRekordboxConfig(cfg *Config) *RekordboxConfig {
	if cfg.Rekordbox == nil {
		cfg.Rekordbox = &RekordboxConfig{}
	}
	return cfg.Rekordbox
}

func defaultAdapterKind(sourceType SourceType) string {
	switch sourceType {
	case SourceTypeSoundCloud:
		return "scdl"
	default:
		return ""
	}
}

func osEnvMap() map[string]string {
	result := map[string]string{}
	for _, pair := range os.Environ() {
		pieces := strings.SplitN(pair, "=", 2)
		if len(pieces) == 2 {
			result[pieces[0]] = pieces[1]
		}
	}
	return result
}

func EnsureConfigDir(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}
	return nil
}

func copyBoolPtr(in *bool) *bool {
	if in == nil {
		return nil
	}
	value := *in
	return &value
}

func boolPtr(v bool) *bool {
	return &v
}
