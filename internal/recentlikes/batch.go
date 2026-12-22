package recentlikes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
)

const failedName = "failed.json"

type transferDirState int

const (
	transferDirUnused transferDirState = iota
	transferDirFailed
	transferDirReady
	transferDirBlocked
)

type transferFailure struct {
	Version      int       `json:"version"`
	SourceID     string    `json:"sourceId"`
	SoundCloudID string    `json:"soundcloudId"`
	Revision     string    `json:"revision"`
	TransferMode string    `json:"transferMode,omitempty"`
	FailedAt     time.Time `json:"failedAt"`
}

func checkTransfersRoot(cfg settings) error {
	root := filepath.Join(cfg.HoldingDir, transfersDirName)
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || !private(info) {
		return errors.New("the transfers folder must be accessible by its owner only (chmod 700)")
	}
	return nil
}

// inspectTransferDir classifies holdingDir/transfers/<id>. A clean unused
// directory or a verified definitive failed transfer permits a new transfer;
// a fully validated completed holding (claim, receipt, and verified audio)
// permits reuse without a new transfer. Any incomplete claim, tampered file,
// or unexpected entry fails closed as blocked.
func inspectTransferDir(ctx context.Context, cfg settings, t track) (transferDirState, string, error) {
	if err := checkTransfersRoot(cfg); err != nil {
		return transferDirBlocked, "", err
	}
	id := t.id()
	dir := filepath.Join(cfg.HoldingDir, transfersDirName, id)
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return transferDirUnused, "", nil
	}
	if err != nil {
		return transferDirBlocked, "", err
	}
	if !info.IsDir() || !private(info) {
		return transferDirBlocked, "", nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return transferDirBlocked, "", nil
	}
	var names []string
	for _, e := range entries {
		switch e.Name() {
		case ".DS_Store", ".localized":
		default:
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return transferDirUnused, "", nil
	}
	if len(names) == 2 && names[0] == claimName && names[1] == failedName {
		claimData, claimInfo, err := readCanonical(filepath.Join(dir, claimName), 64<<10)
		if err != nil || !private(claimInfo) {
			return transferDirBlocked, "", nil
		}
		var claim transferClaim
		if decodeStrict(claimData, &claim) != nil ||
			claim.Version != 1 || claim.SourceID != engine.LikesSourceID || claim.SoundCloudID != id ||
			claim.TransferMode != transferSCDL || !revisionPattern.MatchString(claim.Revision) || claim.ClaimedAt.IsZero() {
			return transferDirBlocked, "", nil
		}
		failedData, failedInfo, err := readCanonical(filepath.Join(dir, failedName), 64<<10)
		if err != nil || !private(failedInfo) {
			return transferDirBlocked, "", nil
		}
		var failed transferFailure
		if decodeStrict(failedData, &failed) != nil ||
			failed.Version != 1 || failed.SourceID != engine.LikesSourceID || failed.SoundCloudID != id ||
			failed.TransferMode != transferSCDL || failed.Revision != claim.Revision || failed.FailedAt.IsZero() {
			return transferDirBlocked, "", nil
		}
		return transferDirFailed, "", nil
	}
	if len(names) == 3 && t.Duration > 0 {
		committedPath := filepath.Join(cfg.HoldingDir, batchDirName, committedDirName, id+".json")
		if _, err := os.Lstat(committedPath); !errors.Is(err, fs.ErrNotExist) {
			return transferDirBlocked, "", nil
		}
		p, err := validateBatchConfig(cfg)
		if err != nil {
			return transferDirBlocked, "", err
		}
		vh, err := validateHoldingDir(ctx, p, dir, id, time.Duration(t.Duration)*time.Millisecond, true)
		if err != nil {
			if ctx.Err() != nil {
				return transferDirBlocked, "", ctx.Err()
			}
			return transferDirBlocked, "", nil
		}
		return transferDirReady, vh.sha256, nil
	}
	return transferDirBlocked, "", nil
}

// batchReusableHolding returns an already-verified holding directory for t
// (either configured priorHoldingDir or validated holdingDir/transfers/<id>)
// without permitting a new transfer when a per-ID holding is blocked or
// tampered.
func batchReusableHolding(ctx context.Context, cfg settings, t track) (string, error) {
	priorDir, err := batchPrior(ctx, cfg, t)
	if err != nil {
		return "", err
	}
	state, _, err := inspectTransferDir(ctx, cfg, t)
	if err != nil {
		return "", err
	}
	if state == transferDirBlocked {
		return "", fmt.Errorf("transfer folder for %s already has a tampered file or incomplete claim", t.id())
	}
	if state == transferDirReady {
		if priorDir != "" {
			return "", fmt.Errorf("conflicting holding folders exist for track %s", t.id())
		}
		return filepath.Join(cfg.HoldingDir, transfersDirName, t.id()), nil
	}
	return priorDir, nil
}

func removeIfEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return os.Remove(dir)
	}
	return nil
}

func onlyClaimIn(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	sawClaim := false
	for _, e := range entries {
		switch e.Name() {
		case ".DS_Store", ".localized":
		case claimName:
			info, err := os.Lstat(filepath.Join(dir, claimName))
			if err != nil || !info.Mode().IsRegular() || !private(info) {
				return false
			}
			sawClaim = true
		default:
			return false
		}
	}
	return sawClaim
}

func writeFailedIn(dir string, t track, revision string) error {
	data, err := json.Marshal(transferFailure{
		Version:      1,
		SourceID:     engine.LikesSourceID,
		SoundCloudID: t.id(),
		Revision:     revision,
		TransferMode: transferSCDL,
		FailedAt:     time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	return fileops.CreateDurable(filepath.Join(dir, failedName), data)
}

func (j *job) transferBatchTrack(ctx context.Context, r row, t track, revision string, p *progress) (dir, sum string, size int64, err error) {
	transfersRoot := filepath.Join(j.cfg.HoldingDir, transfersDirName)
	if err := ensurePrivateDir(transfersRoot); err != nil {
		return "", "", 0, err
	}
	state, _, err := inspectTransferDir(ctx, j.cfg, t)
	if err != nil {
		return "", "", 0, err
	}
	if state == transferDirBlocked || state == transferDirReady {
		return "", "", 0, fmt.Errorf("transfer folder for %s already has a saved file or incomplete claim", t.id())
	}
	dir = filepath.Join(transfersRoot, t.id())
	if state == transferDirFailed {
		if err := errors.Join(
			os.Remove(filepath.Join(dir, failedName)),
			os.Remove(filepath.Join(dir, claimName)),
		); err != nil {
			return "", "", 0, fmt.Errorf("reset failed transfer: %w", err)
		}
	} else if err := ensurePrivateDir(dir); err != nil {
		return "", "", 0, err
	}

	sum, size, err = j.transferSCDLIn(ctx, dir, t, revision, p)
	if err != nil {
		if _, statErr := os.Lstat(filepath.Join(dir, claimName)); errors.Is(statErr, fs.ErrNotExist) {
			_ = removeIfEmpty(dir)
			return "", "", 0, err
		}
		if ctx.Err() == nil && !errors.Is(err, engine.ErrInterrupted) && onlyClaimIn(dir) {
			_ = writeFailedIn(dir, t, revision)
		}
		return "", "", 0, err
	}

	one := result{Source: engine.LikesSourceID, Tracks: []saved{{
		ID: r.ID, Position: r.Position, Title: r.Title, Artist: r.Artist,
		Outcome: "new", Publication: "published", Playback: "unavailable", SHA256: sum,
	}}}
	if err := writeReceiptIn(dir, one); err != nil {
		return "", "", 0, err
	}
	return dir, sum, size, nil
}

func (j *job) publishBatch(ctx context.Context, list listing, revision string, ids []string, events io.Writer) (result, error) {
	if list.revision != revision {
		return result{}, engine.ErrDiscoveryChanged
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	selected := make([]row, 0, len(want))
	for _, r := range list.rows {
		if !want[r.ID] {
			continue
		}
		if r.Status != "new" {
			return result{}, errors.New("a selected track is not eligible")
		}
		selected = append(selected, r)
	}
	if len(selected) != len(want) {
		return result{}, errors.New("a selected track is not eligible")
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			return result{}, fmt.Errorf("%s is required", tool)
		}
	}
	for _, r := range selected {
		if err := j.confirm(ctx, list.tracks[r.ID]); err != nil {
			return result{}, err
		}
	}
	if h, err := loadHistory(j.cfg); err != nil {
		return result{}, err
	} else if h.digest != list.history {
		return result{}, engine.ErrDiscoveryChanged
	} else {
		for _, r := range selected {
			state, readySum, err := inspectTransferDir(ctx, j.cfg, list.tracks[r.ID])
			if err != nil || state == transferDirBlocked || j.status(h, list.tracks[r.ID], false) != "new" {
				return result{}, engine.ErrDiscoveryChanged
			}
			expected := list.readyDigests[r.ID]
			if r.ID == list.priorID {
				expected = "" // The prior save lives outside transfers/<id>.
			}
			if readySum != expected {
				return result{}, engine.ErrDiscoveryChanged
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result{}, err
	}
	selRef, err := prepareWindow(j.cfg, revision, selected, list.window)
	if err != nil {
		return result{}, err
	}

	res := result{Source: engine.LikesSourceID, Tracks: make([]saved, len(selected))}
	for i, r := range selected {
		res.Tracks[i] = saved{
			ID:          r.ID,
			Position:    r.Position,
			Title:       r.Title,
			Artist:      r.Artist,
			Outcome:     "failed",
			Publication: "unpublished",
			Playback:    "unavailable",
		}
	}

	for i := len(selected) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return result{}, err
		}
		r := selected[i]
		t := list.tracks[r.ID]
		h, err := loadHistory(j.cfg)
		if err != nil {
			return result{}, err
		}
		p := &progress{out: json.NewEncoder(events), id: r.ID}
		p.emit("starting", "", 0)
		if h.ids[r.ID] || j.status(h, t, false) != "new" {
			p.emit("finished", "failed", 0)
			fmt.Fprintf(events, "udl-recent-likes: track %s: %v\n", r.ID, engine.ErrDiscoveryChanged)
			continue
		}

		if err := checkBatchSpace(j.cfg); err != nil {
			p.emit("finished", "failed", 0)
			return result{}, fmt.Errorf("track %s: %w", r.ID, err)
		}
		priorDir, err := batchReusableHolding(ctx, j.cfg, t)
		if err != nil {
			p.emit("finished", "failed", 0)
			if ctx.Err() != nil || errors.Is(err, engine.ErrInterrupted) {
				return result{}, err
			}
			fmt.Fprintf(events, "udl-recent-likes: track %s: %v\n", r.ID, err)
			continue
		}
		// Earlier transfers can take hours. Never replace a reviewed holding
		// with a new transfer, or adopt one that appeared after approval.
		expected := list.readyDigests[r.ID]
		var expectedDir string
		if r.ID == list.priorID {
			expectedDir = j.cfg.PriorHoldingDir
		} else if expected != "" {
			expectedDir = filepath.Join(j.cfg.HoldingDir, transfersDirName, r.ID)
		}
		if priorDir != expectedDir {
			p.emit("finished", "failed", 0)
			return result{}, engine.ErrDiscoveryChanged
		}
		if priorDir != "" {
			commitSum, err := batchCommit(ctx, j.cfg, selRef, t, priorDir, expected)
			if err != nil {
				p.emit("finished", "failed", 0)
				return result{}, err
			}
			if !revisionPattern.MatchString(commitSum) {
				p.emit("finished", "failed", 0)
				return result{}, errors.New("commit returned an invalid digest")
			}
			res.Tracks[i].Outcome = "new"
			res.Tracks[i].Publication = "published"
			res.Tracks[i].Playback = "unavailable"
			res.Tracks[i].SHA256 = commitSum
			p.committed(res.Tracks[i], 0)
			continue
		}

		trackDir, sum, size, err := j.transferBatchTrack(ctx, r, t, revision, p)
		if err != nil {
			p.emit("finished", "failed", 0)
			if ctx.Err() != nil || errors.Is(err, engine.ErrInterrupted) {
				return result{}, err
			}
			fmt.Fprintf(events, "udl-recent-likes: track %s: %v\n", r.ID, err)
			continue
		}
		if err := ctx.Err(); err != nil {
			p.emit("finished", "failed", 0)
			return result{}, err
		}
		commitSum, err := batchCommit(ctx, j.cfg, selRef, t, trackDir, sum)
		if err != nil {
			p.emit("finished", "failed", 0)
			return result{}, err
		}
		if commitSum != sum {
			p.emit("finished", "failed", 0)
			return result{}, errors.New("committed file digest differs from verified transfer")
		}
		res.Tracks[i].Outcome = "new"
		res.Tracks[i].Publication = "published"
		res.Tracks[i].Playback = "unavailable"
		res.Tracks[i].SHA256 = commitSum
		total := size
		if p.bytes != size {
			total = 0 // scdl adds tags after the last observed size.
		}
		p.committed(res.Tracks[i], total)
	}
	return res, nil
}

// A subsequent track can stop the worker before its final reply. Report the
// verified result only after the file and both history records have committed.
func (p *progress) committed(track saved, total int64) {
	_ = p.out.Encode(struct {
		Type      string `json:"type"`
		Source    string `json:"sourceId"`
		ID        string `json:"soundcloudId"`
		Phase     string `json:"phase"`
		Outcome   string `json:"outcome"`
		Bytes     int64  `json:"bytes,omitempty"`
		Total     int64  `json:"totalBytes,omitempty"`
		Committed saved  `json:"committed"`
	}{"progress", engine.LikesSourceID, p.id, "finished", "success", p.bytes, total, track})
}
