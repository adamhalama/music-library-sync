package config

import (
	"fmt"
	"math"
)

type SourceType string

const (
	SourceTypeSpotify    SourceType = "spotify"
	SourceTypeSoundCloud SourceType = "soundcloud"
)

type Config struct {
	Version     int                `yaml:"version"`
	Defaults    Defaults           `yaml:"defaults"`
	Sources     []Source           `yaml:"sources"`
	Rekordbox   *RekordboxConfig   `yaml:"rekordbox,omitempty"`
	LibrarySync *LibrarySyncConfig `yaml:"library_sync,omitempty"`
}

type Defaults struct {
	SCDL                  SCDLNames      `yaml:"scdl,omitempty"`
	Deemix                DeemixSettings `yaml:"deemix,omitempty"`
	StateDir              string         `yaml:"state_dir"`
	ArchiveFile           string         `yaml:"archive_file"`
	Threads               int            `yaml:"threads"`
	ContinueOnError       bool           `yaml:"continue_on_error"`
	CommandTimeoutSeconds int            `yaml:"command_timeout_seconds"`
}

type Source struct {
	ID                  string                `yaml:"id"`
	Type                SourceType            `yaml:"type"`
	Enabled             bool                  `yaml:"enabled"`
	TargetDir           string                `yaml:"target_dir"`
	URL                 string                `yaml:"url"`
	StateFile           string                `yaml:"state_file,omitempty"`
	SelectedPlaylistIDs []int                 `yaml:"-"`
	DisableSyncMode     bool                  `yaml:"-"`
	DownloadStageDir    string                `yaml:"-"`
	AppendOnlyStaging   bool                  `yaml:"-"`
	DownloadArchivePath string                `yaml:"-"`
	DeezerARL           string                `yaml:"-"`
	SpotifyClientID     string                `yaml:"-"`
	SpotifyClientSecret string                `yaml:"-"`
	DeemixRuntimeDir    string                `yaml:"-"`
	Sync                SyncPolicy            `yaml:"sync,omitempty"`
	RekordboxImport     RekordboxImportPolicy `yaml:"rekordbox_import,omitempty"`
	Adapter             AdapterSpec           `yaml:"adapter"`
}

type SyncPolicy struct {
	BreakOnExisting *bool  `yaml:"break_on_existing,omitempty"`
	AskOnExisting   *bool  `yaml:"ask_on_existing,omitempty"`
	LocalIndexCache *bool  `yaml:"local_index_cache,omitempty"`
	AppendOnly      bool   `yaml:"append_only,omitempty"`
	DownloadOrder   string `yaml:"download_order,omitempty"`
}

type RekordboxImportPolicy struct {
	NewOnly *bool `yaml:"new_only,omitempty"`
}

type AdapterSpec struct {
	SCDLNames      `yaml:",inline"`
	DeemixSettings `yaml:",inline"`
	Kind           string   `yaml:"kind"`
	ExtraArgs      []string `yaml:"extra_args,omitempty"`
	MinVersion     string   `yaml:"min_version,omitempty"`
}

type RekordboxConfig struct {
	DBDir        string                      `yaml:"db_dir,omitempty"`
	PythonBin    string                      `yaml:"python_bin,omitempty"`
	PythonPath   string                      `yaml:"python_path,omitempty"`
	BackupDir    string                      `yaml:"backup_dir,omitempty"`
	Analysis     RekordboxAnalysisConfig     `yaml:"analysis,omitempty"`
	PlaylistSync RekordboxPlaylistSyncConfig `yaml:"playlist_sync,omitempty"`
}

// Default BPM range for udl's analysis; matches Rekordbox's 108–215 setting.
const (
	DefaultAnalysisBPMMin = 108.0
	DefaultAnalysisBPMMax = 215.0
	AnalysisBPMLimitMin   = 40.0
	AnalysisBPMLimitMax   = 300.0
)

// RekordboxAnalysisConfig holds settings for `udl rekordbox analyse` and the
// analysis after imports. A nil bound means the default.
type RekordboxAnalysisConfig struct {
	BPMMin *float64 `yaml:"bpm_min,omitempty"`
	BPMMax *float64 `yaml:"bpm_max,omitempty"`
}

// AnalysisBPMRange returns the configured BPM range, filling in defaults.
func (c Config) AnalysisBPMRange() (float64, float64) {
	min, max := DefaultAnalysisBPMMin, DefaultAnalysisBPMMax
	if c.Rekordbox != nil {
		if v := c.Rekordbox.Analysis.BPMMin; v != nil {
			min = *v
		}
		if v := c.Rekordbox.Analysis.BPMMax; v != nil {
			max = *v
		}
	}
	return min, max
}

// ValidateAnalysisBPMRange checks a resolved BPM range.
func ValidateAnalysisBPMRange(min, max float64) error {
	if math.IsNaN(min) || math.IsNaN(max) || min < AnalysisBPMLimitMin || max > AnalysisBPMLimitMax || min >= max {
		return fmt.Errorf("rekordbox.analysis BPM range %g–%g is invalid; need %g <= bpm_min < bpm_max <= %g", min, max, AnalysisBPMLimitMin, AnalysisBPMLimitMax)
	}
	return nil
}

type RekordboxPlaylistSyncConfig struct {
	Jobs []RekordboxPlaylistSyncJob `yaml:"jobs,omitempty"`
}

type RekordboxPlaylistSyncJob struct {
	ID                  string `yaml:"id"`
	MusicPlaylist       string `yaml:"music_playlist,omitempty"`
	MusicPlaylistID     string `yaml:"music_playlist_id,omitempty"`
	RekordboxPlaylist   string `yaml:"rekordbox_playlist,omitempty"`
	RekordboxPlaylistID string `yaml:"rekordbox_playlist_id,omitempty"`
	Mode                string `yaml:"mode,omitempty"`
	CreatePlaylist      *bool  `yaml:"create_playlist,omitempty"`
}

func DefaultConfig() Config {
	return Config{
		Version: 1,
		Defaults: Defaults{
			StateDir:              defaultStateDir(),
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []Source{},
	}
}
