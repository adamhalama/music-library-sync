package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/jaa/update-downloads/internal/config"
)

func stageLike(
	ctx context.Context,
	scratch string,
	track SoundCloudRemoteTrack,
	download func(context.Context, config.Source) error,
) (relative, sha256Hex string, err error) {
	if ctx.Err() != nil {
		return "", "", ErrInterrupted
	}
	if download == nil {
		return "", "", errors.New("SoundCloud like downloader is required")
	}
	if err := validateStageLikeTrack(track); err != nil {
		return "", "", err
	}
	if err := validateLikeScratchDir(scratch); err != nil {
		return "", "", err
	}

	stage := scdlDownloadStage{
		downloadStage: downloadStage{dir: scratch, target: scratch},
	}
	if err := stage.prepare(nil); err != nil {
		return "", "", fmt.Errorf("prepare SoundCloud like stage: %w", err)
	}

	noBreak := false
	source := config.Source{
		ID:                  LikesSourceID,
		Type:                config.SourceTypeSoundCloud,
		Enabled:             true,
		TargetDir:           stage.dir,
		URL:                 track.URL,
		StateFile:           filepath.Join(stage.dir, scdlPrivateState),
		DownloadStageDir:    stage.dir,
		DownloadArchivePath: filepath.Join(stage.dir, scdlPrivateArchive),
		Sync: config.SyncPolicy{
			BreakOnExisting: &noBreak,
		},
		Adapter: config.AdapterSpec{
			Kind: "scdl",
		},
	}

	downloadErr := download(ctx, source)
	if mismatchErr := stage.checkSelectionMismatch(); mismatchErr != nil {
		if ctx.Err() != nil || isLikeInterruptErr(downloadErr) {
			return "", "", errors.Join(mismatchErr, ErrInterrupted)
		}
		return "", "", mismatchErr
	}
	if ctx.Err() != nil || isLikeInterruptErr(downloadErr) {
		return "", "", ErrInterrupted
	}
	if downloadErr != nil {
		return "", "", fmt.Errorf("download SoundCloud track %s: %w", track.ID, downloadErr)
	}

	rel, stagedPath, err := verifyStagedLike(stage, track.ID)
	if err != nil {
		return "", "", err
	}
	sum, err := hashVerifiedStageFile(stagedPath, rel)
	if err != nil {
		return "", "", err
	}
	if ctx.Err() != nil {
		return "", "", ErrInterrupted
	}
	return rel, sum, nil
}

func validateStageLikeTrack(track SoundCloudRemoteTrack) error {
	if track.ID == "" || strings.Trim(track.ID, "0123456789") != "" {
		return fmt.Errorf("invalid SoundCloud track ID %q", track.ID)
	}
	if !likeURL.MatchString(track.URL) && track.URL != "https://api.soundcloud.com/tracks/"+track.ID {
		return errors.New("invalid URL for a single track")
	}
	return nil
}

func validateLikeScratchDir(scratch string) error {
	canonical, err := filepath.EvalSymlinks(scratch)
	if err != nil || !filepath.IsAbs(scratch) || canonical != scratch || strings.ContainsFunc(scratch, unicode.IsControl) || strings.ContainsAny(scratch, "%$") {
		return errors.New("unsafe SoundCloud scratch directory")
	}
	entries, err := os.ReadDir(scratch)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("SoundCloud scratch directory must be empty")
	}
	return nil
}

func verifyStagedLike(stage scdlDownloadStage, trackID string) (rel, stagedPath string, err error) {
	completed, err := stage.completedFiles()
	if err != nil {
		return "", "", err
	}
	if len(completed) == 0 {
		return "", "", fmt.Errorf("SoundCloud downloader completed without a record for track %s", trackID)
	}
	for _, entry := range completed {
		if entry.ID != trackID {
			return "", "", fmt.Errorf("%w: completed track %s, want %s", errSoundCloudSelectionMismatch, entry.ID, trackID)
		}
	}
	if len(completed) != 1 {
		return "", "", fmt.Errorf("expected one completed SoundCloud record for track %s, got %d", trackID, len(completed))
	}

	rel, err = likeRelative(stage.dir, completed[0].Path)
	if err != nil {
		return "", "", err
	}
	stagedPath, err = stage.regularPath(rel)
	if err != nil {
		return "", "", err
	}
	files, err := stage.stagedFiles()
	if err != nil {
		return "", "", err
	}
	for _, fileRel := range files {
		if fileRel != rel && !isDownloadSidecar(fileRel) {
			return "", "", fmt.Errorf("staged file has no completion record: %s", fileRel)
		}
		if _, err := stage.regularPath(fileRel); err != nil {
			return "", "", err
		}
	}
	return rel, stagedPath, nil
}

func hashVerifiedStageFile(stagedPath, rel string) (string, error) {
	lstatInfo, err := os.Lstat(stagedPath)
	if err != nil {
		return "", err
	}
	if !lstatInfo.Mode().IsRegular() {
		return "", fmt.Errorf("staged path %q has a symlink or non-regular component", rel)
	}
	file, err := os.Open(stagedPath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || !os.SameFile(lstatInfo, info) {
		return "", fmt.Errorf("staged path %q changed during verification", rel)
	}
	if info.Size() == 0 {
		return "", fmt.Errorf("staged media file %q is empty", rel)
	}

	hasher := sha256.New()
	written, err := io.Copy(hasher, file)
	if err != nil {
		return "", err
	}
	if written != info.Size() {
		return "", fmt.Errorf("media file %q changed during verification", rel)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func isLikeInterruptErr(err error) bool {
	return errors.Is(err, ErrInterrupted) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
