package librarysync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/fileops"
)

type File struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
	SHA256  string    `json:"sha256,omitempty"`
	info    fs.FileInfo
}

var (
	errNotRegular = errors.New("not a regular file")
	errSymlink    = errors.New("symlink in library path")
)

type filesystem interface {
	Check(ctx context.Context) error
	List(ctx context.Context, folder string) ([]File, error)
	Stat(ctx context.Context, path string) (*File, error)
	DeleteStat(ctx context.Context, path string) (*File, error)
	Hash(ctx context.Context, path string) (string, error)
	HashMany(ctx context.Context, paths []string) (map[string]string, map[string]error, error)
	Read(ctx context.Context, path string, dst io.Writer) error
}

type localFS struct{ root string }

func (l localFS) path(relative string) (string, error) {
	full, err := PeerPath(l.root, relative)
	if err != nil {
		return "", err
	}
	resolved, err := fileops.ResolveSymlinks(full)
	if err != nil {
		return "", err
	}
	if full != resolved {
		return "", fmt.Errorf("%q: %w", relative, errSymlink)
	}
	return full, nil
}

func (l localFS) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if info, err := os.Stat(l.root); err != nil || !info.IsDir() {
		return fmt.Errorf("library root %q is not an accessible directory", l.root)
	}
	return nil
}

func (l localFS) List(ctx context.Context, folder string) ([]File, error) {
	if err := l.Check(ctx); err != nil {
		return nil, err
	}
	start, err := l.path(folder)
	if err != nil {
		return nil, err
	}
	var files []File
	err = filepath.WalkDir(start, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == start && folder != "." {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relative, err := filepath.Rel(l.root, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if ignoredPath(relative) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if path == start && !entry.IsDir() {
			return fmt.Errorf("library folder %q is not a directory", folder)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files = append(files, File{Path: relative, Size: info.Size(), ModTime: info.ModTime()})
		return nil
	})
	return files, err
}

func (l localFS) Stat(ctx context.Context, relative string) (*File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	full, err := l.path(relative)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q: %w", full, errNotRegular)
	}
	return &File{Path: relative, Size: info.Size(), ModTime: info.ModTime(), info: info}, nil
}

// DeleteStat walks the spelling on disk. A case- or normalization-insensitive
// lookup can otherwise resolve a peer path to a different local file.
func (l localFS) DeleteStat(ctx context.Context, relative string) (*File, error) {
	if _, err := PeerPath(l.root, relative); err != nil {
		return nil, err
	}
	parent := l.root
	for _, name := range strings.Split(relative, "/") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(parent)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		index := slices.IndexFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == name })
		if index == -1 {
			return nil, nil
		}
		if entries[index].Type()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%q: %w", relative, errSymlink)
		}
		parent = filepath.Join(parent, name)
	}
	return l.Stat(ctx, relative)
}

func (l localFS) Hash(ctx context.Context, path string) (string, error) {
	sum := sha256.New()
	if err := l.Read(ctx, path, sum); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sum.Sum(nil)), nil
}

func (l localFS) HashMany(ctx context.Context, paths []string) (map[string]string, map[string]error, error) {
	hashes := make(map[string]string, len(paths))
	errs := make(map[string]error)
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		sum, err := l.Hash(ctx, p)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			errs[p] = err
			continue
		}
		hashes[p] = sum
	}
	return hashes, errs, nil
}

func (l localFS) Read(ctx context.Context, path string, dst io.Writer) error {
	file, err := l.Stat(ctx, path)
	if err != nil {
		return err
	}
	if file == nil {
		return fmt.Errorf("%q: %w", path, fs.ErrNotExist)
	}
	full, _ := PeerPath(l.root, path)
	reader, err := os.Open(full)
	if err != nil {
		return err
	}
	defer reader.Close()
	_, err = io.Copy(dst, contextReader{ctx, reader})
	return err
}

type contextReader struct {
	ctx context.Context
	in  io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.in.Read(p)
}
