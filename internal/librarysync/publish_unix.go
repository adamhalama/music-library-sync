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
	"strings"

	"github.com/jaa/update-downloads/internal/engine"
	"golang.org/x/sys/unix"
)

func publishTrackPlatform(ctx context.Context, scratch, library string, relParts, destParts []string, sha256Hex string) (bool, error) {
	scratchDir, err := openDirNoFollow(unix.AT_FDCWD, scratch)
	if err != nil {
		return false, fmt.Errorf("open scratch root %q: %w", scratch, err)
	}
	defer scratchDir.Close()

	rel := strings.Join(relParts, "/")
	srcParent, closeSrc, err := walkDirs(ctx, scratchDir, relParts[:len(relParts)-1], false)
	if err != nil {
		return false, fmt.Errorf("open scratch track %q: %w", rel, err)
	}
	defer closeSrc()

	fileName := relParts[len(relParts)-1]
	if hasSrc, err := inspectDirEntry(srcParent, fileName); err != nil {
		return false, err
	} else if !hasSrc {
		return false, fmt.Errorf("open scratch track %q: %w", rel, os.ErrNotExist)
	}
	src, srcInfo, err := openRegularNoFollow(srcParent, fileName)
	if err != nil {
		return false, fmt.Errorf("open scratch track %q: %w", rel, err)
	}
	defer src.Close()

	libraryDir, err := openDirNoFollow(unix.AT_FDCWD, library)
	if err != nil {
		return false, fmt.Errorf("open library root %q: %w", library, err)
	}
	defer libraryDir.Close()

	destParent, closeDest, err := walkDirs(ctx, libraryDir, destParts[:len(destParts)-1], true)
	if err != nil {
		return false, fmt.Errorf("prepare destination %q: %w", strings.Join(destParts, "/"), err)
	}
	defer closeDest()

	if hasDest, err := inspectDirEntry(destParent, fileName); err != nil {
		return false, err
	} else if hasDest {
		if err := hashMatches(ctx, src, srcInfo.Size(), sha256Hex); err != nil {
			return false, fmt.Errorf("scratch track %q: %w", rel, err)
		}
		if err := verifyDestFile(ctx, destParent, fileName, sha256Hex); err != nil {
			return false, err
		}
		return false, nil
	}

	return copyAndInstall(ctx, destParent, fileName, src, srcInfo.Size(), sha256Hex)
}

// A crash can leave a visible link before its parent directory was
// synced. Reopen through the publisher's exact, no-follow path walk.
func recoverPublishedLike(ctx context.Context, library, relative, sum string) error {
	parts, err := validatePublishRelative(engine.LikesSourceID, relative)
	if err != nil {
		return err
	}
	root, err := openDirNoFollow(unix.AT_FDCWD, library)
	if err != nil {
		return err
	}
	defer root.Close()
	destParent, closeParent, err := walkDirs(ctx, root, append([]string{engine.LikesSourceID}, parts[:len(parts)-1]...), false)
	if errors.Is(err, errPathAlias) {
		return engine.ErrLikeDestinationConflict
	}
	if err != nil {
		return err
	}
	defer closeParent()
	name := parts[len(parts)-1]
	if exists, err := inspectDirEntry(destParent, name); errors.Is(err, errPathAlias) {
		return engine.ErrLikeDestinationConflict
	} else if err != nil {
		return err
	} else if !exists {
		return os.ErrNotExist
	}
	if err := verifyDestFile(ctx, destParent, name, sum); errors.Is(err, errDigestMismatch) || errors.Is(err, errEmptyMedia) || errors.Is(err, errNotRegular) {
		return engine.ErrLikeDestinationConflict
	} else if err != nil {
		return err
	}
	return destParent.Sync()
}

// Keep each lookup relative to an open directory. Leave new directories in
// place on failure, since another writer could already be using the name.
func walkDirs(ctx context.Context, root *os.File, parts []string, create bool) (*os.File, func(), error) {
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
		exists, err := inspectDirEntry(cur, name)
		if err == nil && !exists && create {
			if err = unix.Mkdirat(int(cur.Fd()), name, 0755); err == nil {
				err = cur.Sync()
			} else if errors.Is(err, unix.EEXIST) {
				err = nil
			}
			if err == nil {
				exists, err = inspectDirEntry(cur, name)
			}
		}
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

func copyAndInstall(ctx context.Context, destParent *os.File, fileName string, src *os.File, wantSize int64, wantSHA string) (bool, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return false, err
	}
	tmpName := fmt.Sprintf("%s%x%s", publishTempPrefix, raw, publishTempSuffix)
	fd, err := unix.Openat(int(destParent.Fd()), tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return false, fmt.Errorf("create temporary file: %w", err)
	}
	tmp := os.NewFile(uintptr(fd), tmpName)
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
		}
		if tmpName != "" {
			_ = unix.Unlinkat(int(destParent.Fd()), tmpName, 0)
		}
	}()

	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, sum), contextReader{ctx, src})
	if err != nil {
		return false, fmt.Errorf("copy track: %w", err)
	}
	if n <= 0 || n != wantSize || hex.EncodeToString(sum.Sum(nil)) != wantSHA {
		return false, errors.New("scratch track failed SHA-256 verification")
	}
	err = errors.Join(tmp.Sync(), tmp.Close())
	tmp = nil
	if err != nil {
		return false, fmt.Errorf("flush temporary file: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	if _, err := inspectDirEntry(destParent, fileName); err != nil {
		return false, err
	}
	if err := unix.Linkat(int(destParent.Fd()), tmpName, int(destParent.Fd()), fileName, 0); err != nil {
		if !errors.Is(err, unix.EEXIST) {
			return false, fmt.Errorf("install %q: %w", fileName, err)
		}
		if hasExact, aliasErr := inspectDirEntry(destParent, fileName); aliasErr != nil {
			return false, aliasErr
		} else if !hasExact {
			return false, fmt.Errorf("destination %q collided with an on-disk alias", fileName)
		}
		return false, verifyDestFile(ctx, destParent, fileName, wantSHA)
	}
	unlinkErr := unix.Unlinkat(int(destParent.Fd()), tmpName, 0)
	if unlinkErr == nil {
		tmpName = ""
	}
	if err := errors.Join(destParent.Sync(), unlinkErr); err != nil {
		return true, fmt.Errorf("finalize %q: %w", fileName, err)
	}
	return true, nil
}

func openDirNoFollow(dirFD int, name string) (*os.File, error) {
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%q: %w", name, errSymlink)
		}
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func openRegularNoFollow(parent *os.File, name string) (*os.File, os.FileInfo, error) {
	// O_NONBLOCK prevents blocking if a FIFO occupies the path.
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, nil, errSymlink
		}
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errNotRegular
	} else if err == nil && info.Size() <= 0 {
		err = errEmptyMedia
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func verifyDestFile(ctx context.Context, destParent *os.File, fileName, wantSHA string) error {
	f, info, err := openRegularNoFollow(destParent, fileName)
	if err != nil {
		return fmt.Errorf("destination %q: %w", fileName, err)
	}
	defer f.Close()
	if err := hashMatches(ctx, f, info.Size(), wantSHA); err != nil {
		return fmt.Errorf("destination %q: %w", fileName, err)
	}
	return nil
}

var errEmptyMedia = errors.New("empty file")
var errDigestMismatch = errors.New("SHA-256 mismatch")

func hashMatches(ctx context.Context, f *os.File, wantSize int64, wantSHA string) error {
	sum := sha256.New()
	n, err := io.Copy(sum, contextReader{ctx, f})
	if err != nil {
		return err
	}
	if n != wantSize {
		return errors.New("file size changed during verification")
	}
	if hex.EncodeToString(sum.Sum(nil)) != wantSHA {
		return errDigestMismatch
	}
	return nil
}

func inspectDirEntry(dir *os.File, want string) (bool, error) {
	// Stat first. A concurrent no-clobber install between these two reads
	// will then be visible by its exact name in the directory listing.
	var st unix.Stat_t
	statErr := unix.Fstatat(int(dir.Fd()), want, &st, unix.AT_SYMLINK_NOFOLLOW)
	if statErr != nil && !errors.Is(statErr, unix.ENOENT) {
		return false, statErr
	}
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
	if hasExact, err := checkDirEntryAliases(entries, want); err != nil || hasExact {
		return hasExact, err
	}
	if statErr == nil {
		return false, fmt.Errorf("ambiguous on-disk spelling for %q", want)
	}
	return false, nil
}
