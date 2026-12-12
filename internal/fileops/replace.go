package fileops

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

var (
	statFile   = os.Stat
	renameFile = os.Rename
	removeFile = os.Remove
)

// ReplaceFileSafely replaces targetPath with tempPath while preserving the
// previous target content as a rollback backup until replacement succeeds.
func ReplaceFileSafely(tempPath string, targetPath string) error {
	temp := strings.TrimSpace(tempPath)
	target := strings.TrimSpace(targetPath)
	if temp == "" {
		return fmt.Errorf("replacement temp path is empty")
	}
	if target == "" {
		return fmt.Errorf("replacement target path is empty")
	}
	if temp == target {
		return fmt.Errorf("replacement temp and target paths must differ")
	}

	tempInfo, err := statFile(temp)
	if err != nil {
		return fmt.Errorf("stat replacement temp %q: %w", temp, err)
	}
	if tempInfo.IsDir() {
		return fmt.Errorf("replacement temp path is a directory: %s", temp)
	}

	backup := target + ".udl.bak"
	if _, err := os.Lstat(backup); err == nil {
		return fmt.Errorf("replacement backup already exists: %s", backup)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat replacement backup %q: %w", backup, err)
	}

	hadTarget := false
	if targetInfo, err := statFile(target); err == nil {
		if targetInfo.IsDir() {
			return fmt.Errorf("replacement target path is a directory: %s", target)
		}
		// Reserve the backup name before moving the original. A concurrent
		// replacement or leftover backup must never be overwritten.
		reservation, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("reserve replacement backup: %w", err)
		}
		if err := reservation.Close(); err != nil {
			_ = removeFile(backup)
			return fmt.Errorf("close replacement backup: %w", err)
		}
		hadTarget = true
		if err := renameFile(target, backup); err != nil {
			_ = removeFile(backup)
			return fmt.Errorf("move existing target to backup: %w", err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat replacement target %q: %w", target, err)
	}

	if err := renameFile(temp, target); err != nil {
		if hadTarget {
			if rollbackErr := renameFile(backup, target); rollbackErr != nil {
				return fmt.Errorf("replace failed (%v) and rollback failed (%w)", err, rollbackErr)
			}
		}
		return fmt.Errorf("replace target with temp: %w", err)
	}

	if hadTarget {
		if err := removeFile(backup); err != nil {
			return fmt.Errorf("cleanup replacement backup %q: %w", backup, err)
		}
	}
	return nil
}

// ReplaceConfirmedFile checks that the target still matches the file the user
// approved, including any content changes visible in its size or timestamps.
func ReplaceConfirmedFile(temp, target string, original os.FileInfo) error {
	current, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if original == nil || !current.Mode().IsRegular() || !os.SameFile(original, current) ||
		current.Size() != original.Size() || !current.ModTime().Equal(original.ModTime()) {
		return fmt.Errorf("replacement target changed: %s: %w", target, os.ErrExist)
	}
	return ReplaceFileSafely(temp, target)
}
