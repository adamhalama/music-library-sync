package recentlikes

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
)

const (
	claimName   = "claim.json"
	receiptName = "receipt.json"
	partName    = "transfer.part"
	maxBytes    = 2 << 30
)

type transferClaim struct {
	Version      int       `json:"version"`
	SourceID     string    `json:"sourceId"`
	SoundCloudID string    `json:"soundcloudId"`
	Revision     string    `json:"revision"`
	TransferMode string    `json:"transferMode,omitempty"`
	ClaimedAt    time.Time `json:"claimedAt"`
}

// unclaimed fails once the holding directory has been used. An unexpected
// entry counts as used, because it can be the remains of a transfer.
func (j *job) unclaimed() error {
	return unclaimedIn(j.cfg.HoldingDir)
}

func unclaimedIn(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch e.Name() {
		case ".DS_Store", ".localized":
		case receiptName:
			return errors.New("this holding directory already has its saved track")
		default:
			if _, err := os.Lstat(filepath.Join(dir, receiptName)); errors.Is(err, fs.ErrNotExist) {
				return errors.New("this holding directory is not empty or its transfer was interrupted")
			}
			return errors.New("this holding directory already has its saved track")
		}
	}
	return nil
}

// transfer saves the selected track. The claim is durable before the first
// audio byte is requested and is never removed, so no outcome permits a
// second transfer.
func (j *job) transfer(ctx context.Context, t track, revision string, p *progress) (sum string, size int64, err error) {
	if j.cfg.TransferMode == transferSCDL {
		return j.transferSCDL(ctx, t, revision, p)
	}
	address, err := j.downloadAddress(ctx, t)
	if err != nil {
		return "", 0, err
	}
	if err := errors.Join(ctx.Err(), j.unclaimed()); err != nil {
		return "", 0, err
	}
	if err := j.claim(ctx, t, revision); err != nil {
		return "", 0, err
	}

	part := filepath.Join(j.cfg.HoldingDir, partName)
	sum, size, err = j.download(ctx, address, part, p)
	if err != nil {
		return "", 0, fmt.Errorf("download: %w", err)
	}
	return sum, size, j.keep(ctx, part, t, sum, size)
}

// claim fails if another transfer already has the holding directory.
func (j *job) claim(ctx context.Context, t track, revision string) error {
	return j.claimIn(ctx, j.cfg.HoldingDir, t, revision)
}

func (j *job) claimIn(ctx context.Context, dir string, t track, revision string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	claim := transferClaim{
		Version:      1,
		SourceID:     engine.LikesSourceID,
		SoundCloudID: t.id(),
		Revision:     revision,
		TransferMode: j.cfg.TransferMode,
		ClaimedAt:    time.Now().UTC(),
	}
	data, err := json.Marshal(claim)
	if err != nil {
		return err
	}
	if err := fileops.CreateDurable(filepath.Join(dir, claimName), data); err != nil {
		return fmt.Errorf("claim the transfer: %w", err)
	}
	return nil
}

// keep verifies the audio and moves it to its final name in the holding
// directory.
func (j *job) keep(ctx context.Context, part string, t track, sum string, size int64) error {
	return j.keepIn(ctx, j.cfg.HoldingDir, part, t, sum, size)
}

func (j *job) keepIn(ctx context.Context, dir, part string, t track, sum string, size int64) error {
	ext, err := verifyAudio(ctx, part, time.Duration(t.Duration)*time.Millisecond)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A link never replaces an existing name.
	final := filepath.Join(dir, "soundcloud-"+t.id()+ext)
	if err := os.Link(part, final); err != nil {
		return fmt.Errorf("save: %w", err)
	}
	if err := checkSaved(final, sum, size); err != nil {
		return err
	}
	if err := errors.Join(fileops.SyncExisting(final), os.Remove(part), fileops.SyncExisting(final)); err != nil {
		return fmt.Errorf("save: %w", err)
	}
	return nil
}

func (j *job) writeReceipt(res result) error {
	return writeReceiptIn(j.cfg.HoldingDir, res)
}

func writeReceiptIn(dir string, res result) error {
	data, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return fileops.CreateDurable(filepath.Join(dir, receiptName), data)
}

// downloadAddress uses the provider's own download endpoint. There is no
// fallback to the stream.
func (j *job) downloadAddress(ctx context.Context, t track) (string, error) {
	var link struct {
		Address string `json:"redirectUri"`
	}
	err := j.api(ctx, "/tracks/"+t.id()+"/download", url.Values{}, &link)
	var status statusError
	if errors.As(err, &status) && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
		return "", errors.New("SoundCloud does not offer this download to guests")
	}
	if err != nil {
		return "", fmt.Errorf("request the download: %w", err)
	}
	u, err := url.Parse(link.Address)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" ||
		!strings.HasSuffix(u.Host, ".sndcdn.com") || strings.HasSuffix(strings.ToLower(u.Path), ".m3u8") {
		return "", errors.New("SoundCloud returned an unexpected download address")
	}
	return u.String(), nil
}

func (j *job) download(ctx context.Context, address, part string, p *progress) (string, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	stalled := time.AfterFunc(j.stall, cancel)
	defer stalled.Stop()
	resp, err := j.open(ctx, address)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	want := resp.ContentLength
	if want <= 0 || want > maxBytes || resp.Header.Get("Content-Encoding") != "" {
		return "", 0, errors.New("the file size is missing or unreasonable")
	}
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 128<<10)
	var last time.Time
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			stalled.Reset(j.stall)
			if p.bytes += int64(n); p.bytes > want {
				return "", 0, errors.New("the file is larger than announced")
			}
			h.Write(buf[:n])
			if _, err := f.Write(buf[:n]); err != nil {
				return "", 0, err
			}
			if time.Since(last) >= 250*time.Millisecond {
				last = time.Now()
				p.emit("downloading", "", 0)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", 0, errors.New("the connection was interrupted")
		}
	}
	if p.bytes != want {
		return "", 0, errors.New("the file is incomplete")
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), want, nil
}

func checkSaved(path, sum string, size int64) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || n != size || fmt.Sprintf("%x", h.Sum(nil)) != sum {
		return errors.New("the saved file differs from the download")
	}
	return nil
}
