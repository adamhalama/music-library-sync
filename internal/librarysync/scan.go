package librarysync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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
	settings      config.LibrarySyncConfig
	appendFolders []string
	poll          time.Duration
	settle        time.Duration
}

func NewScanner(cfg config.Config, options ScanOptions) (Scanner, error) {
	settings, err := config.ResolveLibrarySync(cfg)
	if err != nil {
		return Scanner{}, err
	}
	if settings.Root == "" || settings.Navidrome.ScanLock == "" || settings.Navidrome.URL == "" || settings.Navidrome.Username == "" {
		return Scanner{}, fmt.Errorf("library_sync.root and navidrome.scan_lock, url, and username must be set")
	}
	if (options.WaitSettled || options.IfChanged) && (settings.Syncthing.APIURL == "" || settings.Syncthing.FolderID == "") {
		return Scanner{}, fmt.Errorf("library_sync.syncthing.api_url and folder_id must be set")
	}
	settings.Root, err = fileops.ResolveSymlinks(settings.Root)
	if err != nil {
		return Scanner{}, err
	}
	settle := time.Duration(settings.Navidrome.SettleSeconds) * time.Second
	if settle == 0 {
		settle = time.Minute
	}
	scanner := Scanner{settings: settings, poll: time.Second, settle: settle}
	for _, source := range cfg.Sources {
		folder, err := appendOnlyPath(settings.Root, source)
		if err != nil {
			return Scanner{}, err
		}
		if folder != "" {
			scanner.appendFolders = append(scanner.appendFolders, folder)
		}
	}
	return scanner, nil
}

func (s Scanner) Run(ctx context.Context, options ScanOptions) (ScanResult, error) {
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = DefaultScanTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	lockPath := s.settings.Navidrome.ScanLock
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return ScanResult{}, fmt.Errorf("create scan lock directory: %w", err)
	}
	lock, err := openScanLock(lockPath)
	if err != nil {
		return ScanResult{}, fmt.Errorf("open scan lock: %w", err)
	}
	defer lock.Close()
	if info, err := lock.Stat(); err != nil || !info.Mode().IsRegular() {
		return ScanResult{}, fmt.Errorf("scan lock %q must be a regular file", lockPath)
	}
	if err := waitLock(ctx, lock, options.OnWait); err != nil {
		return ScanResult{}, err
	}

	var current *syncthingStatus
	var result ScanResult
	switch {
	case options.WaitSettled:
		current, err = s.waitSettled(ctx)
	case options.IfChanged:
		current, err = s.syncthing(ctx)
	case s.settings.Syncthing.FolderID != "" && s.settings.Syncthing.APIURL != "":
		current, err = s.syncthing(ctx)
		if err != nil {
			result.Warning = "could not read Syncthing sequence for this scan: " + err.Error()
			err = nil
		}
	}
	if err != nil {
		return result, err
	}
	marker := lockPath + ".sequence"
	var stamp string
	if current != nil {
		stamp, err = s.scanStamp(ctx, *current.Sequence)
		if err != nil {
			return result, fmt.Errorf("fingerprint append-only folders: %w", err)
		}
	}
	if options.IfChanged {
		payload, err := os.ReadFile(marker)
		if err != nil && !os.IsNotExist(err) {
			return result, fmt.Errorf("read scan change marker: %w", err)
		}
		if strings.TrimSpace(string(payload)) == stamp {
			result.Skipped = true
			return result, nil
		}
	}
	if err := s.scanNavidrome(ctx); err != nil {
		return result, err
	}
	if current != nil {
		// Record the marker sampled before scanning. A change during the
		// scan must remain eligible for the next run.
		if err := recordScanStamp(marker, stamp); err != nil {
			return result, fmt.Errorf("record scan change marker: %w", err)
		}
	}
	return result, nil
}

func (s Scanner) scanStamp(ctx context.Context, sequence int64) (string, error) {
	if len(s.appendFolders) == 0 {
		return strconv.FormatInt(sequence, 10), nil
	}
	var count, size int64
	var newest time.Time
	local := localFS{s.settings.Root}
	for _, folder := range s.appendFolders {
		start, err := local.path(folder)
		if err != nil {
			return "", err
		}
		err = filepath.WalkDir(start, func(_ string, entry fs.DirEntry, err error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if strings.HasPrefix(comparisonKey(entry.Name()), ".udl-") {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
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
			if info.Mode().IsRegular() {
				count++
				size += info.Size()
				if info.ModTime().After(newest) {
					newest = info.ModTime()
				}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%d %d %d %s", sequence, count, size, newest.UTC().Format(time.RFC3339Nano)), nil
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
