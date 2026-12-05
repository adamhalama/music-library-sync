//go:build unix

package playlistsync

import (
	"context"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

const (
	backupDirectoryFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_DIRECTORY | unix.O_CLOEXEC
	maxBackupDepth       = 128
)

type backupRemovalEntry struct {
	name     string
	stat     unix.Stat_t
	children []backupRemovalEntry
}

func (entry backupRemovalEntry) isDir() bool {
	return entry.stat.Mode&unix.S_IFMT == unix.S_IFDIR
}

type backupRemovalDir struct {
	file   *os.File
	parent *backupRemovalDir
	entry  backupRemovalEntry
	paths  *BackupRetentionPaths
}

func openBackupRemovalRoot(path string, paths BackupRetentionPaths) (*backupRemovalDir, error) {
	fd, err := unix.Open(path, backupDirectoryFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("open backup root: %w", err)
	}
	root := &backupRemovalDir{file: os.NewFile(uintptr(fd), path), paths: &paths}
	if err := unix.Fstat(fd, &root.entry.stat); err != nil {
		root.close()
		return nil, fmt.Errorf("inspect opened backup root: %w", err)
	}
	id, ok := backupFileIdentity(paths.rootInfo)
	if !ok || id != statIdentity(root.entry.stat) {
		root.close()
		return nil, fmt.Errorf("backup root %q is no longer the expected directory", path)
	}
	return root, nil
}

func (d *backupRemovalDir) close() {
	_ = d.file.Close()
}

func (d *backupRemovalDir) openChild(entry backupRemovalEntry) (*backupRemovalDir, error) {
	fd, err := unix.Openat(int(d.file.Fd()), entry.name, backupDirectoryFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("open directory %q: %w", entry.name, err)
	}
	child := &backupRemovalDir{file: os.NewFile(uintptr(fd), entry.name), parent: d, entry: entry, paths: d.paths}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		child.close()
		return nil, fmt.Errorf("inspect opened directory %q: %w", entry.name, err)
	}
	if err := d.checkEntry(entry, stat); err != nil {
		child.close()
		return nil, err
	}
	return child, nil
}

func statIdentity(stat unix.Stat_t) [2]uint64 {
	return [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}
}

func (d *backupRemovalDir) statEntry(name string) (unix.Stat_t, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(d.file.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return stat, fmt.Errorf("inspect %q: %w", name, err)
	}
	if stat.Dev != d.entry.stat.Dev {
		return stat, fmt.Errorf("%q is a mount point", name)
	}
	return stat, nil
}

func (d *backupRemovalDir) checkEntry(entry backupRemovalEntry, stat unix.Stat_t) error {
	if stat.Dev != d.entry.stat.Dev {
		return fmt.Errorf("%q is a mount point", entry.name)
	}
	if statIdentity(stat) != statIdentity(entry.stat) || stat.Mode&unix.S_IFMT != entry.stat.Mode&unix.S_IFMT {
		return fmt.Errorf("%q is no longer the expected entry", entry.name)
	}
	return nil
}

// Recheck the opened directory and all its ancestors up to the pinned root.
func (d *backupRemovalDir) checkLocation() error {
	for current := d; current.parent != nil; current = current.parent {
		stat, err := current.parent.statEntry(current.entry.name)
		if err != nil {
			return err
		}
		if err := current.parent.checkEntry(current.entry, stat); err != nil {
			return err
		}
	}
	return nil
}

func (d *backupRemovalDir) inspect(ctx context.Context, name string, expected fs.FileInfo) (backupRemovalEntry, error) {
	stat, err := d.statEntry(name)
	entry := backupRemovalEntry{name: name, stat: stat}
	if err != nil {
		return entry, err
	}
	id, ok := backupFileIdentity(expected)
	if !ok || id != statIdentity(stat) || !entry.isDir() {
		return entry, fmt.Errorf("%q is no longer the expected directory", name)
	}
	err = d.inspectDirectory(ctx, &entry, 0)
	return entry, err
}

// Read the entire candidate before unlinking anything so inspection errors preserve it.
func (d *backupRemovalDir) inspectDirectory(ctx context.Context, entry *backupRemovalEntry, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth >= maxBackupDepth {
		return fmt.Errorf("directory %q exceeds the backup cleanup depth limit", entry.name)
	}
	child, err := d.openChild(*entry)
	if err != nil {
		return err
	}
	defer child.close()

	names, err := child.file.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("read directory %q: %w", entry.name, err)
	}
	entry.children = make([]backupRemovalEntry, 0, len(names))
	for _, name := range names {
		stat, err := child.statEntry(name)
		if err != nil {
			return err
		}
		next := backupRemovalEntry{name: name, stat: stat}
		if next.isDir() {
			if err := child.inspectDirectory(ctx, &next, depth+1); err != nil {
				return err
			}
		}
		entry.children = append(entry.children, next)
	}
	return nil
}

func (d *backupRemovalDir) remove(ctx context.Context, entry backupRemovalEntry, freed *backupBytes) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.isDir() {
		child, err := d.openChild(entry)
		if err != nil {
			return err
		}
		defer child.close()
		for _, next := range entry.children {
			if err := child.remove(ctx, next, freed); err != nil {
				return err
			}
		}
		return d.unlink(ctx, child, entry.name, unix.AT_REMOVEDIR)
	}

	stat, err := d.statEntry(entry.name)
	if err != nil {
		return err
	}
	if err := d.checkEntry(entry, stat); err != nil {
		return err
	}
	if err := d.unlink(ctx, d, entry.name, 0); err != nil {
		return err
	}
	freed.add(backupBytes{size: stat.Size})
	return nil
}

func (d *backupRemovalDir) unlink(ctx context.Context, location *backupRemovalDir, name string, flags int) error {
	if err := d.paths.recheck(); err != nil {
		return fmt.Errorf("%w: %w", errBackupPathsChanged, err)
	}
	if err := location.checkLocation(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(d.file.Fd()), name, flags); err != nil {
		return fmt.Errorf("unlink %q: %w", name, err)
	}
	return nil
}
