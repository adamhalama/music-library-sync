//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package librarysync

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	if !validRelative(e.Path) || e.Path == "." {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("invalid library-relative path %q", e.Path)}
	}
	if l.protected(e.Path) {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("protected library path %q", e.Path)}
	}
	parts := strings.Split(e.Path, "/")
	dirParts, fileName := parts[:len(parts)-1], parts[len(parts)-1]

	if e.Absent {
		origParent, closeOrig, err := walkDirsExact(ctx, rootDir, dirParts)
		if errors.Is(err, os.ErrNotExist) {
			return QuarantineResult{Path: e.Path, Status: quarantineStatusAbsent}
		}
		if err != nil {
			return QuarantineResult{Path: e.Path, Status: quarantineStatusFailed, Error: fmt.Sprintf("verify absence of %q: %v", e.Path, err)}
		}
		defer closeOrig()
		exists, err := hasExactDirEntry(origParent, fileName)
		if err != nil {
			return QuarantineResult{Path: e.Path, Status: quarantineStatusFailed, Error: fmt.Sprintf("verify absence of %q: %v", e.Path, err)}
		}
		if exists {
			return QuarantineResult{Path: e.Path, Status: quarantineStatusFailed, Error: fmt.Sprintf("%q appeared after the delete plan was shown", e.Path)}
		}
		return QuarantineResult{Path: e.Path, Status: quarantineStatusAbsent}
	}

	if e.Size < 0 || !validSHA256Hex(e.SHA256) {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("invalid quarantine manifest for %q", e.Path)}
	}

	origParent, closeOrig, err := walkDirsExact(ctx, rootDir, dirParts)
	if err != nil {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("open parent of %q: %v", e.Path, err)}
	}
	defer closeOrig()

	exists, err := hasExactDirEntry(origParent, fileName)
	if err != nil {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("inspect %q: %v", e.Path, err)}
	}
	if !exists {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("%q changed after the delete plan was shown (missing)", e.Path)}
	}

	var st unix.Stat_t
	if err := unix.Fstatat(int(origParent.Fd()), fileName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("stat %q: %v", e.Path, err)}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("%q: %v", e.Path, errNotRegular)}
	}
	if st.Size != e.Size || !time.Unix(st.Mtim.Unix()).Equal(e.ModTime) {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("%q changed after the delete plan was shown", e.Path)}
	}

	quarParts := make([]string, 0, 2+len(dirParts))
	quarParts = append(quarParts, quarantineDirName, runDir)
	quarParts = append(quarParts, dirParts...)
	quarDir, closeQuar, err := walkDirsMode(ctx, rootDir, quarParts, true, 0o700, true)
	if err != nil {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("create quarantine directory for %q: %v", e.Path, err)}
	}
	defer closeQuar()

	quarFull := filepath.Join(l.root, filepath.FromSlash(strings.Join(append(quarParts, fileName), "/")))

	if hook := quarantineHookBeforeRename; hook != nil {
		hook(l.root, e.Path)
	}
	if err := unix.Renameat(int(origParent.Fd()), fileName, int(quarDir.Fd()), fileName); err != nil {
		return QuarantineResult{Path: e.Path, Status: quarantineStatusKept, Error: fmt.Sprintf("move %q to quarantine: %v", e.Path, err)}
	}
	if hook := quarantineHookAfterRename; hook != nil {
		hook(l.root, e.Path, quarFull)
	}

	moved, movedInfo, openErr := openRegularFileNoFollow(quarDir, fileName)
	if openErr != nil {
		_ = quarDir.Sync()
		_ = origParent.Sync()
		return QuarantineResult{
			Path:       e.Path,
			Status:     quarantineStatusFailed,
			Quarantine: quarFull,
			Error:      fmt.Sprintf("moved %q is not a regular file; left in quarantine at %q: %v", e.Path, quarFull, openErr),
		}
	}
	sum := sha256.New()
	n, readErr := io.Copy(sum, contextReader{ctx, moved})
	_ = moved.Close()

	matched := readErr == nil &&
		n == e.Size &&
		movedInfo.Size() == e.Size &&
		movedInfo.ModTime().Equal(e.ModTime) &&
		hex.EncodeToString(sum.Sum(nil)) == e.SHA256

	if matched {
		if syncErr := errors.Join(quarDir.Sync(), origParent.Sync()); syncErr != nil {
			return QuarantineResult{
				Path:       e.Path,
				Status:     quarantineStatusFailed,
				Quarantine: quarFull,
				Error:      fmt.Sprintf("sync quarantine for %q (at %q): %v", e.Path, quarFull, syncErr),
			}
		}
		return QuarantineResult{Path: e.Path, Status: quarantineStatusQuarantined, Quarantine: quarFull}
	}

	// Content or metadata did not match the plan: restore the original name
	// without replacing any new entry, and keep the quarantine link intact.
	linkErr := unix.Linkat(int(quarDir.Fd()), fileName, int(origParent.Fd()), fileName, 0)
	_ = quarDir.Sync()
	_ = origParent.Sync()
	if linkErr == nil {
		return QuarantineResult{
			Path:       e.Path,
			Status:     quarantineStatusFailed,
			Quarantine: quarFull,
			Error:      fmt.Sprintf("%q changed during delete; restored original name and kept quarantine copy at %q", e.Path, quarFull),
		}
	}
	if errors.Is(linkErr, unix.EEXIST) {
		return QuarantineResult{
			Path:       e.Path,
			Status:     quarantineStatusFailed,
			Quarantine: quarFull,
			Error:      fmt.Sprintf("%q changed during delete and original name is taken; left in quarantine at %q", e.Path, quarFull),
		}
	}
	return QuarantineResult{
		Path:       e.Path,
		Status:     quarantineStatusFailed,
		Quarantine: quarFull,
		Error:      fmt.Sprintf("%q changed during delete and could not restore (%v); left in quarantine at %q", e.Path, linkErr, quarFull),
	}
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
	for _, entry := range entries {
		if entry == want {
			return true, nil
		}
	}
	return false, nil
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
