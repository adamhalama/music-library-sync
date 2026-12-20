package engine

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/songchange"
)

type ExecSpec struct {
	prepareCommand     func(*exec.Cmd) (func(), error)
	PrepareEnvironment func(env []string) ([]string, func(), error)
	Bin                string
	Args               []string
	Dir                string
	Timeout            time.Duration
	DisplayCommand     string
	RedactOutput       func(string) string
	AbortOnOutput      func(string) error
	Stdin              io.Reader
	StdoutObservers    []func(line string)
	StderrObservers    []func(line string)
}

type ExecResult struct {
	ExitCode    int
	Duration    time.Duration
	Interrupted bool
	TimedOut    bool
	StdoutTail  string
	StderrTail  string
	Err         error
}

type Adapter interface {
	Kind() string
	Binary() string
	MinVersion() string
	Validate(source config.Source) error
	BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (ExecSpec, error)
	RequiredEnv(source config.Source) []string
}

type SyncOptions struct {
	SourceIDs            []string
	DryRun               bool
	TimeoutOverride      time.Duration
	Plan                 bool
	FreeDLCapture        bool
	PlanLimit            int
	PlanWindow           PlanWindow
	PlanWindowBySource   map[string]PlanWindow
	AskOnExisting        bool
	AskOnExistingSet     bool
	ScanGaps             bool
	NoPreflight          bool
	AllowPrompt          bool
	SelectPlanRows       func(sourceID string, rows []PlanRow) (PlanSelectionResult, error)
	ConfirmSongChanges   songchange.Confirmer
	PromptOnExisting     func(sourceID string, preflight SoundCloudPreflight) (bool, error)
	PromptOnSpotifyAuth  func(sourceID string) (bool, error)
	PromptOnDeemixARL    func(sourceID string) (string, error)
	TrackStatus          TrackStatusMode
	appendOnlyTargets    config.AppendOnlyTargets
	appendOnlyTargetsErr error
}

type PlanSelectionResult struct {
	Manifest ExecutionManifest
	Canceled bool
	Rebuild  bool
	Window   PlanWindow
}

type PlanApplyOptions struct {
	DryRun bool
	ctx    context.Context
}

type SyncResult struct {
	Total              int
	Attempted          int
	Succeeded          int
	Failed             int
	Skipped            int
	DependencyFailures int
	KeptSongs          []songchange.Item
	Interrupted        bool
	SkippedLongTracks  []SoundCloudLongTrack       `json:"skipped_long_tracks,omitempty"`
	RenamedOnClash     []SoundCloudRenamedDownload `json:"renamed_on_clash,omitempty"`
}

type SoundCloudRenamedDownload struct {
	OriginalName  string `json:"original_name"`
	PublishedName string `json:"published_name"`
	SourceID      string `json:"source_id"`
	TrackID       string `json:"track_id"`
}

func (rename SoundCloudRenamedDownload) String() string {
	return fmt.Sprintf("[%s] saved as '%s' because '%s' already exists", rename.SourceID, rename.PublishedName, rename.OriginalName)
}

type SoundCloudMode string

const (
	SoundCloudModeBreak    SoundCloudMode = "break"
	SoundCloudModeScanGaps SoundCloudMode = "scan_gaps"
)

type SoundCloudPreflight struct {
	RemoteTotal           int
	KnownCount            int
	ArchiveGapCount       int
	KnownGapCount         int
	FirstExistingIndex    int
	PlannedDownloadCount  int
	Mode                  SoundCloudMode
	SkippedLongTracks     []SoundCloudLongTrack `json:"skipped_long_tracks,omitempty"`
	unresolvedDurationIDs idSet
}

type TrackStatusMode string

const (
	TrackStatusNames TrackStatusMode = "names"
	TrackStatusCount TrackStatusMode = "count"
	TrackStatusNone  TrackStatusMode = "none"
)

type PlanRowStatus string

const (
	PlanRowAlreadyDownloaded PlanRowStatus = "already_downloaded"
	PlanRowMissingNew        PlanRowStatus = "missing_new"
	PlanRowMissingKnownGap   PlanRowStatus = "missing_known_gap"
)

type PlanRow struct {
	// EnumerationOldestFirst carries source ordering through generic selectors.
	EnumerationOldestFirst bool
	Index                  int
	RemoteID               string
	RemoteURL              string
	Title                  string
	Status                 PlanRowStatus
	Toggleable             bool
	SelectedByDefault      bool
}
