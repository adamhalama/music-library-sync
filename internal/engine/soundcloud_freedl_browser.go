package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"

	"github.com/jaa/update-downloads/internal/fileops"
)

var (
	errBrowserDownloadIdleTimeout = errors.New("browser download idle timeout")
	errBrowserDownloadMaxTimeout  = errors.New("browser download max timeout")
)

var (
	openURLInBrowserFn            = openURLInBrowser
	detectBrowserDownloadedFileFn = detectBrowserDownloadedFile
	browserDownloadsDirFn         = defaultBrowserDownloadsDir
	runtimeGOOS                   = runtime.GOOS
	runBrowserCommandFn           = runBrowserCommand
	browserDownloadPollInterval   = 1 * time.Second
)

func isHypedditPurchaseURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	// The host allowlist alone is not enough: this URL is handed to the OS URL
	// handler, so only plain web schemes may pass.
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "hypeddit.com" {
		return true
	}
	return strings.HasSuffix(host, ".hypeddit.com")
}

func defaultBrowserDownloadsDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("UDL_FREEDL_BROWSER_DOWNLOAD_DIR")); override != "" {
		return config.ExpandPath(override)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Downloads"), nil
}

func openURLInBrowser(ctx context.Context, rawURL string) error {
	bin, args, err := browserOpenCommand(rawURL)
	if err != nil {
		return err
	}
	if err := runBrowserCommandFn(ctx, bin, args...); err != nil {
		return fmt.Errorf("browser launch command failed: %w", err)
	}
	return nil
}

func browserOpenCommand(rawURL string) (string, []string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", nil, fmt.Errorf("browser url is empty")
	}

	browserApp := strings.TrimSpace(os.Getenv("UDL_FREEDL_BROWSER_APP"))
	switch runtimeGOOS {
	case "darwin":
		if browserApp != "" {
			return "open", []string{"-a", browserApp, trimmed}, nil
		}
		return "open", []string{"-a", "Helium", trimmed}, nil
	case "linux":
		return "xdg-open", []string{trimmed}, nil
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", trimmed}, nil
	default:
		return "", nil, fmt.Errorf("unsupported platform for browser handoff: %s", runtimeGOOS)
	}
}

func runBrowserCommand(ctx context.Context, bin string, args ...string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail == "" {
			return err
		}
		return fmt.Errorf("%w: %s", err, detail)
	}
	return nil
}

func detectBrowserDownloadedFile(
	ctx context.Context,
	downloadsDir string,
	before map[string]mediaFileSnapshot,
	timeout time.Duration,
	metadata soundCloudFreeDownloadMetadata,
) (string, error) {
	dir := strings.TrimSpace(downloadsDir)
	if dir == "" {
		return "", fmt.Errorf("browser download directory is empty")
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	idleTimeout := resolveBrowserDownloadIdleTimeout(timeout)
	if idleTimeout <= 0 {
		idleTimeout = 1 * time.Minute
	}
	startedAt := time.Now()
	absoluteDeadline := startedAt.Add(timeout)
	lastProgressAt := startedAt
	lastCandidate := ""
	lastCandidateSnapshot := mediaFileSnapshot{}
	lastCandidateSnapshotSet := false
	stableSamples := 0
	inProgressBefore, _ := snapshotBrowserInProgressFiles(dir)

	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		now := time.Now()
		if now.After(absoluteDeadline) {
			return "", fmt.Errorf("%w in %s (max_wait=%s)", errBrowserDownloadMaxTimeout, dir, timeout)
		}
		if now.Sub(lastProgressAt) >= idleTimeout {
			return "", fmt.Errorf("%w in %s (idle_for=%s)", errBrowserDownloadIdleTimeout, dir, idleTimeout)
		}

		after, err := snapshotMediaFiles(dir)
		if err == nil {
			candidate := selectBrowserDownloadCandidate(before, after, metadata)
			if candidate != "" {
				abs := filepath.Join(dir, filepath.FromSlash(candidate))
				candidateSnapshot := after[candidate]
				if abs == lastCandidate &&
					lastCandidateSnapshotSet &&
					candidateSnapshot.Size == lastCandidateSnapshot.Size &&
					!candidateSnapshot.ModTime.After(lastCandidateSnapshot.ModTime) {
					stableSamples++
				} else {
					lastCandidate = abs
					stableSamples = 1
					lastProgressAt = now
					lastCandidateSnapshotSet = true
				}
				lastCandidateSnapshot = candidateSnapshot
				if stableSamples >= 2 {
					return abs, nil
				}
			}
		}
		inProgressAfter, snapshotErr := snapshotBrowserInProgressFiles(dir)
		if snapshotErr == nil {
			if hasBrowserInProgressActivity(inProgressBefore, inProgressAfter) {
				lastProgressAt = now
			}
			inProgressBefore = inProgressAfter
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(browserDownloadPollInterval):
		}
	}
}

func resolveBrowserDownloadIdleTimeout(maxWait time.Duration) time.Duration {
	idle := 1 * time.Minute
	if override := strings.TrimSpace(os.Getenv("UDL_FREEDL_BROWSER_IDLE_TIMEOUT")); override != "" {
		if parsed, err := time.ParseDuration(override); err == nil && parsed > 0 {
			idle = parsed
		}
	}
	if maxWait > 0 && idle > maxWait {
		return maxWait
	}
	return idle
}

func snapshotBrowserInProgressFiles(dir string) (map[string]mediaFileSnapshot, error) {
	snapshots := map[string]mediaFileSnapshot{}
	root := strings.TrimSpace(dir)
	if root == "" {
		return snapshots, nil
	}
	if _, err := os.Stat(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snapshots, nil
		}
		return nil, err
	}

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		name := strings.ToLower(strings.TrimSpace(d.Name()))
		if d.IsDir() {
			if fileops.IsStagingDirName(name) {
				return filepath.SkipDir
			}
			if !isBrowserInProgressName(name) {
				return nil
			}
			info, infoErr := d.Info()
			if infoErr != nil {
				return infoErr
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			snapshots[filepath.ToSlash(rel)] = mediaFileSnapshot{
				Size:    0,
				ModTime: info.ModTime(),
			}
			return filepath.SkipDir
		}
		if !isBrowserInProgressName(name) {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		snapshots[filepath.ToSlash(rel)] = mediaFileSnapshot{
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snapshots, nil
}

func isBrowserInProgressName(name string) bool {
	switch {
	case strings.HasSuffix(name, ".crdownload"):
		return true
	case strings.HasSuffix(name, ".download"):
		return true
	case strings.HasSuffix(name, ".part"):
		return true
	case strings.HasSuffix(name, ".partial"):
		return true
	case strings.HasSuffix(name, ".tmp"):
		return true
	case strings.HasSuffix(name, ".opdownload"):
		return true
	case strings.HasSuffix(name, ".aria2"):
		return true
	default:
		return false
	}
}

func hasBrowserInProgressActivity(
	before map[string]mediaFileSnapshot,
	after map[string]mediaFileSnapshot,
) bool {
	if len(before) != len(after) {
		return true
	}
	for rel, current := range after {
		previous, exists := before[rel]
		if !exists {
			return true
		}
		if current.Size != previous.Size {
			return true
		}
		if current.ModTime.After(previous.ModTime) {
			return true
		}
	}
	return false
}

func selectBrowserDownloadCandidate(
	before map[string]mediaFileSnapshot,
	after map[string]mediaFileSnapshot,
	metadata soundCloudFreeDownloadMetadata,
) string {
	type candidate struct {
		Rel     string
		ModTime time.Time
		Score   int
	}

	candidates := make([]candidate, 0)
	expectedTitle := normalizeTrackKey(metadata.Title)
	expectedArtist := normalizeTrackKey(metadata.Artist)
	for rel, current := range after {
		if _, existed := before[rel]; existed {
			continue
		}
		stem := strings.TrimSpace(strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel)))
		key := normalizeTrackKey(stem)
		score := 0
		if expectedTitle != "" && key != "" && strings.Contains(key, expectedTitle) {
			score += 2
		}
		if expectedArtist != "" && key != "" && strings.Contains(key, expectedArtist) {
			score++
		}
		candidates = append(candidates, candidate{
			Rel:     rel,
			ModTime: current.ModTime,
			Score:   score,
		})
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		if !candidates[i].ModTime.Equal(candidates[j].ModTime) {
			return candidates[i].ModTime.After(candidates[j].ModTime)
		}
		return candidates[i].Rel < candidates[j].Rel
	})
	return candidates[0].Rel
}

func (s *Syncer) stageBrowserDownload(ctx context.Context, sourceID, sourcePath, target string, metadata soundCloudFreeDownloadMetadata) (string, error) {
	stage, err := openDownloadStage(target, sourceID)
	if err != nil {
		return "", err
	}
	defer s.cleanupDownloadStage(sourceID, stage)

	name := filepath.Base(sourcePath)
	if !validStagePath(name) || !isMediaExt(strings.ToLower(filepath.Ext(name))) {
		return "", fmt.Errorf("invalid browser download name %q", name)
	}
	stagedPath := filepath.Join(stage.dir, name)
	info, err := copyBrowserDownload(sourcePath, stagedPath)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := applySoundCloudTrackMetadataFn(ctx, stagedPath, metadata); err != nil {
		s.stageWarning(sourceID, fmt.Errorf("metadata tagging warning for %s: %s", name, metadata.redactError(err)))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	published, err := s.publishBrowserDownload(sourceID, stage, name)
	if err != nil {
		return "", err
	}
	// The browser's copy is the recovery copy until publication succeeds.
	if current, err := os.Lstat(sourcePath); err == nil && sameBrowserFile(info, current) {
		if err := os.Remove(sourcePath); err != nil {
			s.stageWarning(sourceID, fmt.Errorf("remove browser copy %s: %w", sourcePath, err))
		}
	}
	return published, nil
}

func copyBrowserDownload(src, dest string) (os.FileInfo, error) {
	info, err := os.Lstat(src)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("browser download %s is not a regular file", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return nil, err
	}
	if !sameBrowserFile(info, opened) {
		return nil, fmt.Errorf("browser download changed before copying: %s", src)
	}

	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return nil, err
	}
	count, copyErr := io.Copy(out, in)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return nil, err
	}
	after, err := in.Stat()
	if err != nil {
		return nil, err
	}
	if count != info.Size() || !sameBrowserFile(info, after) {
		return nil, fmt.Errorf("browser download changed during copying: %s", src)
	}
	return info, nil
}

func sameBrowserFile(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func (s *Syncer) publishBrowserDownload(sourceID string, stage downloadStage, name string) (string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	candidate := name
	for suffix := 1; ; suffix++ {
		path, err := stage.publish(name, candidate)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		s.stageWarning(sourceID, err)
		candidate = fmt.Sprintf("%s (%d)%s", stem, suffix, ext)
	}
}
func browserDownloadInsideTarget(path, targetDir string) (bool, error) {
	file, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		parent, parentErr := filepath.EvalSymlinks(filepath.Dir(path))
		if parentErr != nil {
			return false, parentErr
		}
		file, err = filepath.Join(parent, filepath.Base(path)), nil
	}
	if err != nil {
		return false, err
	}
	target, err := filepath.EvalSymlinks(targetDir)
	if err != nil {
		return false, err
	}
	relative, err := filepath.Rel(target, file)
	if err != nil {
		return false, err
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)), nil
}
