//go:build darwin || linux

package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jaa/update-downloads/internal/fileops"
	"golang.org/x/sys/unix"
)

// A selected download has a private stage. Track one file through renames,
// never combine bytes from two files, and join before the stage is removed.
func watchStageGrowth(ctx context.Context, dir string, emit func(int64)) func() {
	if !filepath.IsAbs(dir) || dir != filepath.Clean(dir) || dir == "/" {
		return func() {}
	}
	root, err := os.Lstat(dir)
	if err != nil || !root.IsDir() || ctx.Err() != nil {
		return func() {}
	}

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		var last unix.Stat_t
		sample := func() {
			cur, ok := sampleStageMedia(dir, root)
			if !ok || cur.Size <= last.Size || ctx.Err() != nil {
				return
			}
			if last.Size > 0 && (last.Dev != cur.Dev || last.Ino != cur.Ino) {
				return
			}
			last = cur
			emit(cur.Size)
		}
		// Bound work even if a downloader never exits. Reserve an exit sample.
		for polls := 0; polls < 2400; polls++ {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				sample()
				return
			case <-ticker.C:
				sample()
			}
		}
		ticker.Stop()
		select {
		case <-ctx.Done():
		case <-stop:
			sample()
		}
	}()
	return sync.OnceFunc(func() {
		close(stop)
		<-done
	})
}

// Stage entries can be renamed while the downloader runs. Resolve each
// directory relative to its open parent and never follow a link to sample it.
func sampleStageMedia(root string, rootInfo os.FileInfo) (unix.Stat_t, bool) {
	var media unix.Stat_t
	remaining := 256
	var walk func(int, string, int) bool
	walk = func(parent int, name string, depth int) bool {
		if depth > 8 {
			return false
		}
		fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return false
		}
		dir := os.NewFile(uintptr(fd), name)
		defer dir.Close()
		if depth == 0 {
			info, err := dir.Stat()
			if err != nil || !os.SameFile(info, rootInfo) {
				return false
			}
		}
		names, err := dir.Readdirnames(remaining + 1)
		if (err != nil && err != io.EOF) || len(names) > remaining {
			return false
		}
		remaining -= len(names)
		for _, entry := range names {
			if fileops.IsStagingDirName(entry) {
				continue
			}
			var st unix.Stat_t
			if unix.Fstatat(fd, entry, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
				return false
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				if !walk(fd, entry, depth+1) {
					return false
				}
			case unix.S_IFREG:
				base := strings.TrimSuffix(strings.ToLower(entry), ".part")
				switch filepath.Ext(base) {
				case ".mp3", ".flac", ".m4a":
					if st.Nlink != 1 || media.Ino != 0 {
						return false
					}
					media = st
				}
			default:
				return false
			}
		}
		return true
	}
	ok := walk(unix.AT_FDCWD, root, 0)
	return media, ok && media.Size > 0
}
