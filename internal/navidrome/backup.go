// Package navidrome receives standalone SQLite backups from the restricted mirror gate.
package navidrome

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	stamp     = "navidrome-backup-20060102T150405Z.db"
	pending   = ".udl-export-pending"
	keep      = 8
	stale     = 14 * 24 * time.Hour
	clockSkew = 5 * time.Minute
)

var alias = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

// copies returns only our regular files, oldest first (ReadDir sorts by name).
func copies(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, errors.New("cannot read backup directory")
	}
	var names []string
	for _, e := range entries {
		if at, err := time.Parse(stamp, e.Name()); err == nil && at.Format(stamp) == e.Name() && e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// Status checks the actual newest copy even after a failed or interrupted run.
func Status(ctx context.Context, dir string) (time.Time, error) {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return time.Time{}, errors.New("no off-server backup found")
	}
	names, err := copies(dir)
	if err != nil {
		return time.Time{}, err
	}
	var at time.Time
	if len(names) > 0 {
		at, _ = time.Parse(stamp, names[len(names)-1])
	}
	var problems []error
	if _, err := os.Lstat(filepath.Join(dir, pending)); !os.IsNotExist(err) {
		problems = append(problems, errors.New("last export failed, was interrupted or is still running"))
	}
	if at.IsZero() {
		problems = append(problems, errors.New("no off-server backup found"))
	} else {
		if time.Since(at) >= stale {
			problems = append(problems, errors.New("off-server backup is stale (14 days or older)"))
		}
		if at.After(time.Now().Add(clockSkew)) {
			problems = append(problems, errors.New("backup timestamp is in the future"))
		}
		if err := verify(ctx, dir, at.Format(stamp)); err != nil {
			problems = append(problems, err)
		}
	}
	return at, errors.Join(problems...)
}

func Export(ctx context.Context, target, dir string) (time.Time, error) {
	if !alias.MatchString(target) {
		return time.Time{}, errors.New("use a dedicated SSH host alias for --ssh-target")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return time.Time{}, errors.New("cannot create backup directory")
	}
	d, err := os.Open(dir)
	if err != nil {
		return time.Time{}, errors.New("cannot open backup directory")
	}
	defer d.Close()
	info, err := d.Stat()
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return time.Time{}, errors.New("use a private backup directory (0700)")
	}
	if err := lock(d); err != nil {
		return time.Time{}, err
	}
	// Leave the marker in place across errors and process termination.
	marker := filepath.Join(dir, pending)
	if err := os.MkdirAll(marker, 0700); err != nil {
		return time.Time{}, errors.New("cannot record export attempt")
	}
	at, err := receive(ctx, target, dir)
	if err != nil {
		return time.Time{}, err
	}
	if err := d.Sync(); err != nil {
		return at, errors.New("cannot sync backup directory, skipping rotation")
	}
	names, err := copies(dir)
	if err != nil {
		return at, err
	}
	for len(names) > keep {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil {
			return at, errors.New("backup saved but rotation failed")
		}
		names = names[1:]
	}
	if err := os.Remove(marker); err != nil {
		return at, errors.New("backup saved but cannot clear export warning")
	}
	return at, nil
}

func receive(ctx context.Context, target, dir string) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	const partial = ".udl-export.partial"
	path := filepath.Join(dir, partial)
	// The directory lock excludes another writer. Never open a leftover link for writing.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return time.Time{}, errors.New("cannot clear interrupted transfer")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return time.Time{}, errors.New("cannot stage backup")
	}
	defer os.Remove(path)
	at, err := transfer(ctx, target, f)
	if err == nil && f.Sync() != nil {
		err = errors.New("cannot sync staged backup")
	}
	if f.Close() != nil && err == nil {
		err = errors.New("cannot close staged backup")
	}
	if err != nil {
		return time.Time{}, err
	}
	if err := verify(ctx, dir, partial); err != nil {
		return time.Time{}, err
	}
	names, err := copies(dir)
	if err != nil {
		return time.Time{}, err
	}
	name := at.Format(stamp)
	if len(names) > 0 && names[len(names)-1] >= name {
		return time.Time{}, errors.New("export is no newer than the latest backup")
	}
	if ctx.Err() != nil || os.Link(path, filepath.Join(dir, name)) != nil {
		return time.Time{}, errors.New("cannot publish verified backup without replacing existing files")
	}
	return at, nil
}

func transfer(ctx context.Context, target string, f *os.File) (time.Time, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", "-S", "none", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=30", "-o", "ServerAliveInterval=30", "-o", "ServerAliveCountMax=3", "--", target, "udl-mirror export-db")
	started := time.Now()
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return time.Time{}, errors.New("cannot start SSH export")
	}
	stop := context.AfterFunc(ctx, func() { stdout.Close() })
	defer stop()
	at, err := decode(stdout, f, started)
	if err != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if err != nil {
		return time.Time{}, err
	}
	if waitErr != nil {
		return time.Time{}, errors.New("SSH export failed")
	}
	return at, nil
}

func decode(src io.Reader, dst io.Writer, started time.Time) (time.Time, error) {
	r := bufio.NewReaderSize(src, 64<<10)
	line, err := r.ReadSlice('\n')
	var h struct {
		OK      bool
		Format  string
		Size    int64 `json:"size_bytes"`
		SHA256  string
		Created time.Time `json:"created_at"`
	}
	if err != nil || json.Unmarshal(line, &h) != nil || !h.OK || h.Format != "sqlite" || h.Size < 100 || h.Size > 512<<20 {
		return time.Time{}, errors.New("SSH export missing or invalid header")
	}
	if h.Created.Before(started.Add(-clockSkew)) || h.Created.After(time.Now().Add(clockSkew)) {
		return time.Time{}, errors.New("invalid or stale export timestamp")
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(r, h.Size+1))
	if err != nil || n != h.Size || !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), h.SHA256) {
		return time.Time{}, errors.New("incomplete export or SHA-256 mismatch")
	}
	return h.Created.UTC().Truncate(time.Second), nil
}

func verify(ctx context.Context, dir, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// Only internally generated names enter the URI. Ignore user startup scripts and sidecars.
	cmd := exec.CommandContext(ctx, "sqlite3", "-batch", "-init", os.DevNull, "-readonly", "file:"+name+"?immutable=1",
		"PRAGMA quick_check; SELECT starred, play_count FROM annotation LIMIT 0; SELECT id FROM playlist LIMIT 0; SELECT playlist_id, media_file_id FROM playlist_tracks LIMIT 0;")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil || string(out) != "ok\n" {
		return errors.New("SQLite verification failed (check sqlite3 and Navidrome schema)")
	}
	return nil
}
