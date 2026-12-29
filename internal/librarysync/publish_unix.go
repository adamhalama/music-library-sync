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

type installOptions struct {
	allowEmpty bool
	applyMode  bool
	fileMode   uint32
	beforeLink func() (release func(), afterLink func(added bool) error, err error)
}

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

	return copyAndInstall(ctx, destParent, fileName, src, srcInfo.Size(), sha256Hex, installOptions{})
}

func receiveAppendOnlyPlatform(ctx context.Context, l *Library, folder appendFolder, req ReceiveRequest, body io.Reader) (RecordResult, error) {
	rootDir, err := openDirNoFollow(unix.AT_FDCWD, l.root)
	if err != nil {
		return RecordResult{}, fmt.Errorf("open library root %q: %w", l.root, err)
	}
	defer rootDir.Close()

	rootInfo, err := rootDir.Stat()
	if err != nil {
		return RecordResult{}, fmt.Errorf("stat library root %q: %w", l.root, err)
	}
	rootPerm := rootInfo.Mode().Perm()
	fileMode := uint32((rootPerm & 0o666) | 0o600)
	dirMode := uint32((rootPerm & 0o777) | 0o700)

	parts := strings.Split(req.RelativePath, "/")
	dirParts, fileName := parts[:len(parts)-1], parts[len(parts)-1]
	destParent, closeDest, err := walkDirsMode(ctx, rootDir, dirParts, true, dirMode, true)
	if err != nil {
		return RecordResult{}, fmt.Errorf("prepare destination %q: %w", req.RelativePath, err)
	}
	defer closeDest()

	entry := RecordEntry{
		RelativePath: req.RelativePath,
		SHA256:       req.SHA256,
		ProviderID:   req.ProviderID,
	}
	var result RecordResult
	opts := installOptions{
		allowEmpty: true,
		applyMode:  true,
		fileMode:   fileMode,
		beforeLink: func() (func(), func(bool) error, error) {
			lr, release, err := openLockedRecords(l, folder, true)
			if err != nil {
				return nil, nil, err
			}
			absolute, err := lr.validateEntry(entry, true)
			if err != nil {
				release()
				return nil, nil, err
			}
			afterLink := func(_ bool) error {
				result = RecordResult{RelativePath: req.RelativePath}
				if req.ProviderID == "" {
					result.IDNotRecorded = "no id"
					return nil
				}
				if err := lr.appendEntry(entry, absolute); err != nil {
					result.IDNotRecorded = err.Error()
					return nil
				}
				result.RecordedID = req.ProviderID
				return nil
			}
			return release, afterLink, nil
		},
	}
	if _, err := copyAndInstall(ctx, destParent, fileName, body, req.Size, req.SHA256, opts); err != nil {
		return RecordResult{}, err
	}
	return result, nil
}

// A crash can leave a visible link before its parent directory was
// synced. Reopen through the publisher's exact, no-follow path walk.
func verifyPublishedFile(ctx context.Context, library, sourceID, relative, sum string) error {
	parts, err := validatePublishRelative(sourceID, relative)
	if err != nil {
		return err
	}
	root, err := openDirNoFollow(unix.AT_FDCWD, library)
	if err != nil {
		return err
	}
	defer root.Close()
	destParent, closeParent, err := walkDirs(ctx, root, append([]string{sourceID}, parts[:len(parts)-1]...), false)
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
	return walkDirsMode(ctx, root, parts, create, 0o755, false)
}

func walkDirsMode(ctx context.Context, root *os.File, parts []string, create bool, dirMode uint32, applyMode bool) (*os.File, func(), error) {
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
		created := false
		if err == nil && !exists && create {
			if err = unix.Mkdirat(int(cur.Fd()), name, dirMode); err == nil {
				created = true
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
		if err == nil && created {
			if applyMode {
				var st unix.Stat_t
				if err = unix.Fstat(int(next.Fd()), &st); err == nil {
					mode := dirMode | (uint32(st.Mode) & uint32(unix.S_ISGID))
					err = unix.Fchmod(int(next.Fd()), mode)
				}
			}
			if err == nil {
				err = errors.Join(cur.Sync(), next.Sync())
			}
			if err != nil {
				_ = next.Close()
			}
		}
		closeDir()
		if err != nil {
			return nil, nil, err
		}
		cur = next
	}
	return cur, closeDir, nil
}

func copyAndInstall(ctx context.Context, destParent *os.File, fileName string, src io.Reader, wantSize int64, wantSHA string, opts installOptions) (bool, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return false, err
	}
	tmpName := fmt.Sprintf("%s%x%s", publishTempPrefix, raw, publishTempSuffix)
	createMode := uint32(0o644)
	if opts.applyMode {
		createMode = opts.fileMode
	}
	fd, err := unix.Openat(int(destParent.Fd()), tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, createMode)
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
	n, err := io.Copy(io.MultiWriter(tmp, sum), io.LimitReader(contextReader{ctx, src}, wantSize+1))
	if err != nil {
		return false, fmt.Errorf("copy track: %w", err)
	}
	if (!opts.allowEmpty && n <= 0) || n != wantSize || hex.EncodeToString(sum.Sum(nil)) != wantSHA {
		return false, errors.New("scratch track failed SHA-256 verification")
	}
	if opts.applyMode {
		if err := unix.Fchmod(int(tmp.Fd()), opts.fileMode); err != nil {
			return false, fmt.Errorf("set permissions on temporary file: %w", err)
		}
	}
	err = errors.Join(tmp.Sync(), tmp.Close())
	tmp = nil
	if err != nil {
		return false, fmt.Errorf("flush temporary file: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	var afterLink func(added bool) error
	if opts.beforeLink != nil {
		var release func()
		release, afterLink, err = opts.beforeLink()
		if release != nil {
			defer release()
		}
		if err != nil {
			return false, err
		}
	}

	if _, err := inspectDirEntry(destParent, fileName); err != nil {
		return false, err
	}
	if err := unix.Linkat(int(destParent.Fd()), tmpName, int(destParent.Fd()), fileName, 0); err != nil {
		if !errors.Is(err, unix.EEXIST) {
			return false, fmt.Errorf("install %q: %w", fileName, err)
		}
		if hasExact, aliasErr := inspectDirEntry(destParent, fileName); aliasErr != nil {
			return false, fmt.Errorf("%w: %w", errCollision, aliasErr)
		} else if !hasExact {
			return false, fmt.Errorf("%w: destination %q collided with an on-disk alias", errCollision, fileName)
		}
		if verifyErr := verifyDestFileOpts(ctx, destParent, fileName, wantSize, wantSHA, opts.allowEmpty); verifyErr != nil {
			return false, fmt.Errorf("%w: %w", errCollision, verifyErr)
		}
		if unlinkErr := unix.Unlinkat(int(destParent.Fd()), tmpName, 0); unlinkErr == nil {
			tmpName = ""
		}
		if afterLink != nil {
			if err := afterLink(false); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	unlinkErr := unix.Unlinkat(int(destParent.Fd()), tmpName, 0)
	if unlinkErr == nil {
		tmpName = ""
	}
	if err := errors.Join(destParent.Sync(), unlinkErr); err != nil {
		return true, fmt.Errorf("finalize %q: %w", fileName, err)
	}
	if afterLink != nil {
		if err := afterLink(true); err != nil {
			return true, err
		}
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

func openRegularFileNoFollow(parent *os.File, name string) (*os.File, os.FileInfo, error) {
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
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func openRegularNoFollow(parent *os.File, name string) (*os.File, os.FileInfo, error) {
	f, info, err := openRegularFileNoFollow(parent, name)
	if err != nil {
		return nil, nil, err
	}
	if info.Size() <= 0 {
		_ = f.Close()
		return nil, nil, errEmptyMedia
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

func verifyDestFileOpts(ctx context.Context, destParent *os.File, fileName string, wantSize int64, wantSHA string, allowEmpty bool) error {
	var (
		f    *os.File
		info os.FileInfo
		err  error
	)
	if allowEmpty {
		f, info, err = openRegularFileNoFollow(destParent, fileName)
	} else {
		f, info, err = openRegularNoFollow(destParent, fileName)
	}
	if err != nil {
		return fmt.Errorf("destination %q: %w", fileName, err)
	}
	defer f.Close()
	if info.Size() != wantSize {
		return fmt.Errorf("destination %q: %w", fileName, errDigestMismatch)
	}
	if err := hashMatches(ctx, f, wantSize, wantSHA); err != nil {
		return fmt.Errorf("destination %q: %w", fileName, err)
	}
	return nil
}

var (
	errEmptyMedia     = errors.New("empty file")
	errDigestMismatch = errors.New("SHA-256 mismatch")
)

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
