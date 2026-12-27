package bridge

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
)

//go:embed playlist_sync_helper.py
var helperScript string

//go:embed analysis_helper.py
var analysisScript string

//go:embed snapshot_helper.py
var snapshotScript string

type Client struct {
	PythonBin  string
	PythonPath string
}

type Playlist struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Attribute  int      `json:"attribute"`
	ParentID   string   `json:"parent_id"`
	ContentIDs []string `json:"content_ids"`
}

type Content struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	FolderPath string `json:"folder_path"`
}

type InspectResponse struct {
	Playlists []Playlist `json:"playlists"`
	Contents  []Content  `json:"contents"`
}

type ApplyRequest struct {
	DBDir                     string   `json:"db_dir"`
	TargetPlaylistID          string   `json:"target_playlist_id,omitempty"`
	TargetPlaylistName        string   `json:"target_playlist_name"`
	TargetParentID            string   `json:"target_parent_id,omitempty"`
	CreatePlaylistIfMissing   bool     `json:"create_playlist_if_missing"`
	ExpectedCurrentContentIDs []string `json:"expected_current_content_ids"`
	FinalContentIDs           []string `json:"final_content_ids"`
}

// ApplyBatchRequest carries folder-level settings only. Whether an individual
// playlist may be created is decided per operation, so there is deliberately no
// batch-wide create flag here.
type ApplyBatchRequest struct {
	DBDir                 string         `json:"db_dir"`
	TargetFolderID        string         `json:"target_folder_id,omitempty"`
	TargetFolderName      string         `json:"target_folder_name,omitempty"`
	CreateFolderIfMissing bool           `json:"create_folder_if_missing"`
	Operations            []ApplyRequest `json:"operations"`
}

type ApplyResponse struct {
	PlaylistID      string   `json:"playlist_id"`
	PlaylistName    string   `json:"playlist_name"`
	ParentID        string   `json:"parent_id,omitempty"`
	FinalContentIDs []string `json:"final_content_ids"`
	FinalTrackCount int      `json:"final_track_count"`
	CreatedPlaylist bool     `json:"created_playlist"`
}

type ApplyBatchResponse struct {
	FolderID           string          `json:"folder_id,omitempty"`
	FolderName         string          `json:"folder_name,omitempty"`
	CreatedFolder      bool            `json:"created_folder"`
	Responses          []ApplyResponse `json:"responses"`
	FinalPlaylistCount int             `json:"final_playlist_count"`
	FinalTrackCount    int             `json:"final_track_count"`
}

func (c Client) Inspect(ctx context.Context, dbDir string) (InspectResponse, error) {
	var resp InspectResponse
	err := c.run(ctx, map[string]any{
		"op":     "inspect",
		"db_dir": dbDir,
	}, &resp)
	return resp, err
}

func (c Client) Apply(ctx context.Context, req ApplyRequest) (ApplyResponse, error) {
	var resp ApplyResponse
	payload := map[string]any{
		"op":      "apply",
		"request": req,
	}
	err := c.run(ctx, payload, &resp)
	return resp, err
}

func (c Client) ApplyBatch(ctx context.Context, req ApplyBatchRequest) (ApplyBatchResponse, error) {
	var resp ApplyBatchResponse
	payload := map[string]any{
		"op":      "apply_batch",
		"request": req,
	}
	err := c.run(ctx, payload, &resp)
	return resp, err
}

// SourceImportInspectRequest lists the collection rows under one folder.
type SourceImportInspectRequest struct {
	DBDir        string `json:"db_dir"`
	FolderPrefix string `json:"folder_prefix"`
}

type SourceImportContent struct {
	ID string `json:"id"`
	// UUID is filled in for reserved imports only.
	UUID       string `json:"uuid"`
	FolderPath string `json:"folder_path"`
	// CreatedAt is UTC with milliseconds, e.g. 2026-09-19T14:10:27.120Z.
	CreatedAt string `json:"created_at"`
	StockDate string `json:"stock_date"`
}

type SourceImportInspectResponse struct {
	Contents []SourceImportContent `json:"contents"`
}

// SourceImportTags are written onto an imported row.
type SourceImportTags struct {
	Title       string `json:"title"`
	Artist      string `json:"artist,omitempty"`
	Album       string `json:"album,omitempty"`
	Genre       string `json:"genre,omitempty"`
	Label       string `json:"label,omitempty"`
	Comment     string `json:"comment,omitempty"`
	Year        int    `json:"year,omitempty"`
	TrackNo     int    `json:"track_no,omitempty"`
	DiscNo      int    `json:"disc_no,omitempty"`
	DurationSec int    `json:"duration_sec,omitempty"`
	BitRateKbps int    `json:"bit_rate_kbps,omitempty"`
	SampleRate  int    `json:"sample_rate,omitempty"`
	BitDepth    int    `json:"bit_depth,omitempty"`
}

const (
	SourceImportActionImport = "import"
	SourceImportActionUpdate = "update"
)

// SourceImportApplyRow is one row of an import: either a new file ("import")
// or an existing track whose Date Added moves ("update"). Rows are applied in
// order inside one transaction.
type SourceImportApplyRow struct {
	Key               string            `json:"key"`
	Action            string            `json:"action"`
	ContentID         string            `json:"content_id,omitempty"`
	Path              string            `json:"path"`
	ExpectedCreatedAt string            `json:"expected_created_at,omitempty"`
	CreatedAt         string            `json:"created_at"`
	StockDate         string            `json:"stock_date"`
	Tags              *SourceImportTags `json:"tags,omitempty"`
}

type SourceImportApplyRequest struct {
	DBDir        string                 `json:"db_dir"`
	AppendOnly   bool                   `json:"append_only,omitempty"`
	FolderPrefix string                 `json:"folder_prefix,omitempty"`
	Rows         []SourceImportApplyRow `json:"rows"`
}

type SourceImportAppliedRow struct {
	Key       string `json:"key"`
	ContentID string `json:"content_id"`
	UUID      string `json:"uuid,omitempty"` // reserved imports only
	Path      string `json:"path"`
	CreatedAt string `json:"created_at"`
	StockDate string `json:"stock_date"`
}

type SourceImportApplyResponse struct {
	Rows []SourceImportAppliedRow `json:"rows"`
}

func (c Client) SourceImportInspect(ctx context.Context, req SourceImportInspectRequest) (SourceImportInspectResponse, error) {
	var resp SourceImportInspectResponse
	err := c.run(ctx, map[string]any{"op": "source_import_inspect", "request": req}, &resp)
	return resp, err
}

func (c Client) SourceImportApply(ctx context.Context, req SourceImportApplyRequest) (SourceImportApplyResponse, error) {
	var resp SourceImportApplyResponse
	err := c.run(ctx, map[string]any{"op": "source_import_apply", "request": req}, &resp)
	return resp, err
}

// ReservedImportInspectResponse describes the source folder and every Date
// Added and track UUID already used in the library.
type ReservedImportInspectResponse struct {
	LibraryID string                `json:"library_id"`
	Contents  []SourceImportContent `json:"contents"`
	Taken     []string              `json:"taken"`
	UUIDs     []string              `json:"uuids"`
}

// ReservedImportWindow is a Date Added range owned by one approved batch.
// After is exclusive, Through inclusive.
type ReservedImportWindow struct {
	After   string `json:"after"`
	Through string `json:"through"`
}

// ReservedImportRow carries the UUID saved with its reservation. The new row
// is stored with it, so an interrupted import can be recognised.
type ReservedImportRow struct {
	Key       string            `json:"key"`
	UUID      string            `json:"uuid"`
	Path      string            `json:"path"`
	SHA256    string            `json:"sha256"`
	Size      int64             `json:"size"`
	CreatedAt string            `json:"created_at"`
	StockDate string            `json:"stock_date"`
	Tags      *SourceImportTags `json:"tags"`
}

// ReservedImportApplyRequest can only add rows. The helper repeats every
// placement and file check before writing and again before committing.
type ReservedImportApplyRequest struct {
	DBDir        string                 `json:"db_dir"`
	LibraryID    string                 `json:"library_id"`
	FolderPrefix string                 `json:"folder_prefix"`
	Expected     []SourceImportContent  `json:"expected"`
	Windows      []ReservedImportWindow `json:"windows"`
	Rows         []ReservedImportRow    `json:"rows"`
}

func (c Client) ReservedImportInspect(ctx context.Context, req SourceImportInspectRequest) (ReservedImportInspectResponse, error) {
	var resp ReservedImportInspectResponse
	err := c.run(ctx, map[string]any{"op": "reserved_import_inspect", "request": req}, &resp)
	return resp, err
}

func (c Client) ReservedImportApply(ctx context.Context, req ReservedImportApplyRequest) (SourceImportApplyResponse, error) {
	var resp SourceImportApplyResponse
	err := c.run(ctx, map[string]any{"op": "reserved_import_apply", "request": req}, &resp)
	return resp, err
}

func (c Client) run(ctx context.Context, payload map[string]any, out any) error {
	pythonBin := strings.TrimSpace(c.PythonBin)
	if pythonBin == "" {
		pythonBin = "python3"
	}

	dir, err := os.MkdirTemp("", "udl-rb-helper-*")
	if err != nil {
		return fmt.Errorf("create helper temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	helperPath := filepath.Join(dir, "playlist_sync_helper.py")
	if err := os.WriteFile(helperPath, []byte(helperScript), 0o700); err != nil {
		return fmt.Errorf("write helper script: %w", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "analysis_helper.py"), []byte(analysisScript), 0o600); err != nil {
		return fmt.Errorf("write analysis bridge: %w", err)
	}

	if payload["op"] == "snapshot" {
		if err := os.WriteFile(filepath.Join(dir, "snapshot_helper.py"), []byte(snapshotScript), 0o600); err != nil {
			return fmt.Errorf("write snapshot bridge: %w", err)
		}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode helper request: %w", err)
	}

	cmd := exec.CommandContext(ctx, pythonBin, helperPath)
	if payload["op"] == "analysis_apply" {
		// Give the helper time to restore ANLZ files and roll back before killing it.
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 10 * time.Second
	}
	cmd.Stdin = bytes.NewReader(body)
	cmd.Env = c.env()
	engine.InheritSourceLock(ctx, cmd)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			return fmt.Errorf("run pyrekordbox helper: %w", err)
		}
		return fmt.Errorf("run pyrekordbox helper: %w: %s", err, detail)
	}
	if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
		return fmt.Errorf("decode pyrekordbox helper response: %w: %s", err, strings.TrimSpace(stdout.String()))
	}
	return nil
}

func (c Client) env() []string {
	env := os.Environ()
	pythonPath := firstNonEmpty(strings.TrimSpace(c.PythonPath), strings.TrimSpace(os.Getenv("UDL_REKORDBOX_PYTHONPATH")))
	if pythonPath == "" {
		return env
	}
	merged := pythonPath
	if existing := os.Getenv("PYTHONPATH"); strings.TrimSpace(existing) != "" {
		merged += string(os.PathListSeparator) + existing
	}
	result := make([]string, 0, len(env)+1)
	for _, item := range env {
		if strings.HasPrefix(item, "PYTHONPATH=") {
			continue
		}
		result = append(result, item)
	}
	return append(result, "PYTHONPATH="+merged)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
