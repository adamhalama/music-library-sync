package fileops

import (
	"errors"
	"os"
	"path/filepath"
)

// ReplaceDurable atomically replaces path with private, synced contents.
func ReplaceDurable(path string, data []byte) error {
	return writeDurable(path, data, os.Rename)
}

// CreateDurable writes private, synced contents to a new name. It never follows
// or replaces an existing entry, including a dangling symlink.
func CreateDurable(path string, data []byte) error {
	return writeDurable(path, data, os.Link)
}

func writeDurable(path string, data []byte, install func(string, string) error) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".udl-verified-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = install(f.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}

// SyncExisting makes an entry left by an interrupted durable write survive a
// power loss. That write may have stopped before syncing the directory.
func SyncExisting(path string) error {
	for _, name := range []string{path, filepath.Dir(path)} {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}
