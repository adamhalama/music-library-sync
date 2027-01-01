//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package librarysync

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const quarantineDirName = ".udl-quarantine"

// Unexported test hooks for deterministic race injection.
var (
	quarantineHookBeforeRename func(root, relPath string)
	quarantineHookAfterRename  func(root, relPath, quarPath string)
)

func quarantineEntriesPlatform(ctx context.Context, l *Library, entries []QuarantineEntry) ([]QuarantineResult, error) {
	rootDir, err := openDirNoFollow(unix.AT_FDCWD, l.root)
	if err != nil {
		return nil, fmt.Errorf("open library root %q: %w", l.root, err)
	}
	defer rootDir.Close()

	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	runDir := fmt.Sprintf("%s-%x", time.Now().UTC().Format("20060102T150405Z"), raw)

	results := make([]QuarantineResult, len(entries))
	for i, entry := range entries {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		results[i] = quarantineOneEntry(ctx, l, rootDir, runDir, entry)
	}
	return results, nil
}

func quarantineOneEntry(ctx context.Context, l *Library, rootDir *os.File, runDir string, e QuarantineEntry) QuarantineResult {
	result := QuarantineResult{Path: e.Path, Status: quarantineStatusKept}
	fail := func(format string, args ...any) QuarantineResult {
		result.Error = fmt.Sprintf(format, args...)
		return result
	}
	if !validRelative(e.Path) || e.Path == "." || l.protected(e.Path) {
		return fail("protected or invalid library path %q", e.Path)
	}
	if !e.Absent && !validSHA256Hex(e.SHA256) {
		return fail("missing or invalid SHA-256 for %q", e.Path)
	}
	parts := strings.Split(e.Path, "/")
	dirParts, fileName := parts[:len(parts)-1], parts[len(parts)-1]
	exists := false
	origParent, closeOrig, err := walkDirsExact(ctx, rootDir, dirParts)
	if err == nil {
		defer closeOrig()
		exists, err = hasExactDirEntry(origParent, fileName)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	switch {
	case err != nil:
		return fail("inspect %q: %v", e.Path, err)
	case exists == e.Absent:
		return fail("%q changed after the delete plan was shown", e.Path)
	case e.Absent:
		result.Status = quarantineStatusAbsent
		return result
	}

	var st unix.Stat_t
	if err := unix.Fstatat(int(origParent.Fd()), fileName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fail("inspect %q: %v", e.Path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fail("%q: %v", e.Path, errNotRegular)
	}
	if st.Size != e.Size || !time.Unix(st.Mtim.Unix()).Equal(e.ModTime) {
		return fail("%q changed after the delete plan was shown", e.Path)
	}

	quarParts := append([]string{quarantineDirName, runDir}, dirParts...)
	quarDir, closeQuar, err := walkDirsMode(ctx, rootDir, quarParts, true, 0o700, true)
	if err != nil {
		return fail("create quarantine directory for %q: %v", e.Path, err)
	}
	defer closeQuar()
	location := filepath.Join(l.root, filepath.Join(quarParts...), fileName)

	if hook := quarantineHookBeforeRename; hook != nil {
		hook(l.root, e.Path)
	}
	if err := unix.Renameat(int(origParent.Fd()), fileName, int(quarDir.Fd()), fileName); err != nil {
		return fail("move %q to quarantine: %v", e.Path, err)
	}
	result.Status, result.Quarantine = quarantineStatusFailed, location
	if hook := quarantineHookAfterRename; hook != nil {
		hook(l.root, e.Path, location)
	}

	// Verify the moved file itself. A writer that still has it open keeps
	// writing to the quarantined copy, so nothing here ever unlinks it.
	moved, info, err := openRegularFileNoFollow(quarDir, fileName)
	if err != nil {
		// Never link a symlink or other special entry back into the library.
		_ = errors.Join(quarDir.Sync(), origParent.Sync())
		return fail("%q was replaced during delete by something that cannot be read as a file (%v); it is kept at %q", e.Path, err, location)
	}
	matched := info.ModTime().Equal(e.ModTime) && hashMatches(ctx, moved, e.Size, e.SHA256) == nil
	_ = moved.Close()
	if !matched {
		// Give the original name back unless something else already took it.
		// Dropping the quarantine link here could lose the last copy.
		restoreErr := unix.Linkat(int(quarDir.Fd()), fileName, int(origParent.Fd()), fileName, 0)
		_ = errors.Join(quarDir.Sync(), origParent.Sync())
		if restoreErr != nil {
			return fail("%q changed during delete and could not be put back (%v); it is kept at %q", e.Path, restoreErr, location)
		}
		return fail("%q changed during delete; restored it and kept a copy at %q", e.Path, location)
	}
	if err := errors.Join(quarDir.Sync(), origParent.Sync()); err != nil {
		return fail("flush quarantine of %q at %q: %v", e.Path, location, err)
	}
	result.Status = quarantineStatusQuarantined
	return result
}

func hasExactDirEntry(dir *os.File, want string) (bool, error) {
	fd, err := unix.Openat(int(dir.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(fd), ".")
	entries, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return false, err
	}
	return slices.Contains(entries, want), nil
}

func walkDirsExact(ctx context.Context, root *os.File, parts []string) (*os.File, func(), error) {
	cur := root
	closeDir := func() {
		if cur != root {
			_ = cur.Close()
		}
	}
	for _, name := range parts {
		if err := ctx.Err(); err != nil {
			closeDir()
			return nil, nil, err
		}
		exists, err := hasExactDirEntry(cur, name)
		if err == nil && !exists {
			err = os.ErrNotExist
		}
		if err != nil {
			closeDir()
			return nil, nil, err
		}
		next, err := openDirNoFollow(int(cur.Fd()), name)
		closeDir()
		if err != nil {
			return nil, nil, err
		}
		cur = next
	}
	return cur, closeDir, nil
}
