package librarysync

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

const DefaultScanTimeout = 15 * time.Minute

type ScanOptions struct {
	WaitSettled bool
	IfChanged   bool
	Timeout     time.Duration
	OnWait      func(string)
}

type ScanResult struct {
	Skipped bool   `json:"skipped"`
	Warning string `json:"warning,omitempty"`
}

type Scanner struct {
	settings config.LibrarySyncConfig
	poll     time.Duration
	settle   time.Duration
}

func NewScanner(cfg config.Config, _ ScanOptions) (Scanner, error) {
	settings, err := config.ResolveLibrarySync(cfg)
	if err != nil {
		return Scanner{}, err
	}
	if settings.Root == "" || settings.Navidrome.ScanLock == "" || settings.Navidrome.URL == "" || settings.Navidrome.Username == "" {
		return Scanner{}, fmt.Errorf("library_sync.root and navidrome.scan_lock, url, and username must be set")
	}
	settings.Root, err = fileops.ResolveSymlinks(settings.Root)
	if err != nil {
		return Scanner{}, err
	}
	settle := time.Duration(settings.Navidrome.SettleSeconds) * time.Second
	if settle == 0 {
		settle = time.Minute
	}
	return Scanner{settings: settings, poll: time.Second, settle: settle}, nil
}

func (s Scanner) Run(ctx context.Context, options ScanOptions) (ScanResult, error) {
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = DefaultScanTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	skipped, err := s.run(ctx, options)
	if err != nil {
		return ScanResult{}, err
	}
	// Syncthing never delays a scan. Report a stall even when nothing changed.
	return ScanResult{Skipped: skipped, Warning: s.syncthingWarning(ctx)}, nil
}

func (s Scanner) run(ctx context.Context, options ScanOptions) (skipped bool, err error) {
	marker := s.settings.Navidrome.ScanLock + ".sequence"
	var stamp string
	if options.IfChanged {
		if stamp, err = s.fingerprint(ctx); err != nil {
			return false, err
		}
		if saved, err := readScanMarker(marker); err != nil || saved == stamp {
			return err == nil, err
		}
	}
	for {
		if options.WaitSettled {
			if stamp, err = s.waitSettled(ctx, stamp); err != nil {
				return false, err
			}
		}
		current, skipped, err := s.lockedScan(ctx, options, marker, stamp)
		if err != nil || skipped || current == stamp || !options.WaitSettled {
			return skipped, err
		}
		// The library changed while waiting for the lock. Settle again.
		stamp = current
	}
}

// lockedScan holds the lock only while it rechecks and scans. With WaitSettled
// it returns a different fingerprint, without scanning, if settled is stale.
func (s Scanner) lockedScan(ctx context.Context, options ScanOptions, marker, settled string) (current string, skipped bool, err error) {
	lock, err := acquireScanLock(ctx, s.settings.Navidrome.ScanLock, options.OnWait)
	if err != nil {
		return "", false, err
	}
	defer lock.Close()
	if options.IfChanged || options.WaitSettled {
		if current, err = s.fingerprint(ctx); err != nil {
			return "", false, err
		}
	}
	if options.IfChanged {
		if saved, err := readScanMarker(marker); err != nil || saved == current {
			return current, err == nil, err
		}
	}
	if options.WaitSettled && current != settled {
		return current, false, nil
	}
	if err := s.scanNavidrome(ctx); err != nil {
		return current, false, err
	}
	if options.IfChanged {
		// Record the fingerprint sampled before scanning. A change during
		// the scan must remain eligible for the next run.
		if err := recordScanStamp(marker, current); err != nil {
			return current, false, fmt.Errorf("record scan change marker: %w", err)
		}
	}
	return current, false, nil
}

func acquireScanLock(ctx context.Context, lockPath string, onWait func(string)) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create scan lock directory: %w", err)
	}
	lock, err := openScanLock(lockPath)
	if err != nil {
		return nil, fmt.Errorf("open scan lock: %w", err)
	}
	if info, err := lock.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = lock.Close()
		return nil, fmt.Errorf("scan lock %q must be a regular file", lockPath)
	}
	if err := waitLock(ctx, lock, onWait); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

func (s Scanner) waitSettled(ctx context.Context, initial string) (string, error) {
	previous := initial
	var stableSince time.Time
	if previous != "" {
		stableSince = time.Now()
	}
	for {
		if previous != "" {
			if err := pause(ctx, s.poll); err != nil {
				return "", fmt.Errorf("wait for library to settle: %w", err)
			}
		}
		current, err := s.fingerprint(ctx)
		if err != nil {
			return "", err
		}
		now := time.Now()
		switch {
		case stableSince.IsZero() || current != previous:
			previous = current
			stableSince = now
		case now.Sub(stableSince) >= s.settle:
			return current, nil
		}
	}
}

type fingerprintEntry struct {
	path    string
	size    int64
	modTime int64
	inode   uint64
}

func (s Scanner) fingerprint(ctx context.Context) (string, error) {
	root := s.settings.Root
	var entries []fingerprintEntry
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if path == root {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				return fmt.Errorf("library root %q is not a directory", root)
			}
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if ignoredPath(rel) {
			if err == nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		entries = append(entries, fingerprintEntry{
			path:    rel,
			size:    info.Size(),
			modTime: info.ModTime().UnixNano(),
			inode:   fileInode(info),
		})
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("fingerprint library: %w", err)
	}
	slices.SortFunc(entries, func(a, b fingerprintEntry) int {
		return cmp.Compare(a.path, b.path)
	})
	sum := sha256.New()
	for _, entry := range entries {
		fmt.Fprintf(sum, "%s\x00%d\x00%d\x00%d\x00", entry.path, entry.size, entry.modTime, entry.inode)
	}
	return fmt.Sprintf("%x", sum.Sum(nil)), nil
}

func readScanMarker(marker string) (string, error) {
	payload, err := os.ReadFile(marker)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read scan change marker: %w", err)
	}
	return strings.TrimSpace(string(payload)), nil
}

func recordScanStamp(marker string, stamp string) error {
	file, err := os.CreateTemp(filepath.Dir(marker), ".udl-scan-sequence-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := fmt.Fprintln(file, stamp)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), marker)
}
