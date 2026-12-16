//go:build darwin || linux

package navidrome

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sqlite(t *testing.T, path, sql string) string {
	t.Helper()
	out, err := exec.Command("sqlite3", "-init", os.DevNull, path, sql).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

func fixture(t *testing.T) []byte {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 unavailable")
	}
	path := filepath.Join(t.TempDir(), "fixture.db")
	sqlite(t, path, `CREATE TABLE annotation(starred,play_count);
 INSERT INTO annotation VALUES(1,17);
 CREATE TABLE playlist(id,name);
 INSERT INTO playlist VALUES(1,'Mix');
 CREATE TABLE playlist_tracks(playlist_id,media_file_id);
 INSERT INTO playlist_tracks VALUES(1,'track');`)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func reply(data []byte, at time.Time) []byte {
	return append([]byte(fmt.Sprintf(`{"ok":true,"format":"sqlite","created_at":%q,"size_bytes":%d,"sha256":"%x","path":"private"}
`, at.Format(time.RFC3339), len(data), sha256.Sum256(data))), data...)
}

func TestExportRestoreAndRetry(t *testing.T) {
	data := fixture(t)
	bin := t.TempDir()
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "ssh"), []byte(`#!/bin/sh
echo private >&2
case "$*" in *"-S none"*"BatchMode=yes"*"StrictHostKeyChecking=yes"*"-- fixture udl-mirror export-db") ;; *) exit 2;; esac
cat "$REPLY"
exit "$RESULT"
`))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	response := filepath.Join(bin, "reply")
	t.Setenv("REPLY", response)
	t.Setenv("RESULT", "0")
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "exports")
	if _, err := Status(ctx, dir); err == nil {
		t.Fatal("missing backups reported healthy")
	}
	now := time.Now().UTC().Truncate(time.Second)
	run := func(raw []byte, wantOK bool) {
		t.Helper()
		write(response, raw)
		_, err := Export(ctx, "fixture", dir)
		if (err == nil) != wantOK || (err != nil && strings.Contains(err.Error(), "private")) {
			t.Fatalf("export error: %v", err)
		}
	}
	run(reply(data, now.Add(-time.Hour)), false)
	first := now.Add(-time.Minute)
	run(reply(data, first), true)
	original := filepath.Join(dir, first.Format(stamp))
	info, err := os.Stat(original)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("expected a private backup", err)
	}
	valid := reply(data, now)
	corrupt := bytes.Clone(data)
	clear(corrupt[100:200])
	for _, bad := range [][]byte{valid[:len(valid)-1], append(bytes.Clone(valid), 0), bytes.Replace(valid, []byte("Mix"), []byte("mix"), 1), reply(corrupt, now), reply(data, first), []byte("{\"ok\":false,\"error\":\"private\"}\n")} {
		run(bad, false)
		at, err := Status(ctx, dir)
		if !at.Equal(first) || err == nil || !strings.Contains(err.Error(), "failed") {
			t.Fatalf("failed attempt: %v %v", at, err)
		}
	}
	t.Setenv("RESULT", "255")
	run(valid, false)
	t.Setenv("RESULT", "0")
	saved, err := os.ReadFile(original)
	if err != nil || !bytes.Equal(saved, data) {
		t.Fatal("last good backup changed")
	}
	restored := filepath.Join(t.TempDir(), "restored.db")
	write(restored, saved)
	if got := sqlite(t, restored, "PRAGMA integrity_check; SELECT starred,play_count,name,media_file_id FROM annotation,playlist JOIN playlist_tracks ON playlist.id=playlist_id;"); got != "ok\n1|17|Mix|track\n" {
		t.Fatalf("restore: %q", got)
	}
	legacy := filepath.Join(dir, "navidrome-server-20250101T000000Z.db")
	write(legacy, []byte("legacy"))
	for i := 1; i <= 8; i++ {
		run(reply(data, first.Add(time.Duration(i)*time.Second)), true)
	}
	names, err := copies(dir)
	if err != nil || len(names) != 8 || names[0] == first.Format(stamp) {
		t.Fatal(names, err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := Status(ctx, dir); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineStaleAndLock(t *testing.T) {
	data := fixture(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := time.Now().UTC().Add(-15 * 24 * time.Hour).Format(stamp)
	if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Status(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := lock(d); err != nil {
		t.Fatal(err)
	}
	if _, err := Export(context.Background(), "fixture", dir); err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatal(err)
	}
}
