//go:build darwin || linux

package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func writeBytes(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWatchStageGrowthChunkedRenameStall(t *testing.T) {
	dir := t.TempDir()
	writeBytes(t, filepath.Join(dir, ".udl-scdl-state"), 128)
	writeBytes(t, filepath.Join(dir, "Artist", "Album", "cover.jpg"), 4096)
	writeBytes(t, filepath.Join(dir, "Artist", "Album", "track.lrc"), 512)

	samples := make(chan int64, 8)
	stop := watchStageGrowth(context.Background(), dir, func(n int64) { samples <- n })
	defer stop()
	next := func(want int64) {
		t.Helper()
		select {
		case got := <-samples:
			if got != want {
				t.Fatalf("got %d, want %d", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing sample", want)
		}
	}
	part := filepath.Join(dir, "Artist", "Album", "track.mp3.part")
	final := filepath.Join(dir, "Artist", "Album", "track.mp3")
	f, err := os.Create(part)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(make([]byte, 512)); err != nil {
		t.Fatal(err)
	}
	next(512)
	if err := os.Rename(part, final); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-samples:
		t.Fatal("stall emitted", n)
	case <-time.After(350 * time.Millisecond):
	}
	if _, err := f.Write(make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	next(1536)
	tmp := filepath.Join(dir, "replacement")
	writeBytes(t, tmp, 3000)
	if err := os.Rename(tmp, final); err != nil {
		t.Fatal(err)
	}
	stop()
	stop()
	if len(samples) != 0 {
		t.Fatal("counted an unrelated file")
	}
}

func TestWatchStageGrowthCancellation(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	stop := watchStageGrowth(ctx, dir, func(int64) { t.Error("sample after cancellation") })
	cancel()
	writeBytes(t, filepath.Join(dir, "track.m4a"), 500)
	stop()
}

func TestWatchStageGrowthAmbiguousAndUnsafe(t *testing.T) {
	outside := t.TempDir()
	extFile := filepath.Join(outside, "ext.mp3")
	writeBytes(t, extFile, 1024)

	cases := []struct {
		name  string
		setup func(t *testing.T, dir string) string
	}{
		{"two-media", func(t *testing.T, dir string) string {
			writeBytes(t, filepath.Join(dir, "a.mp3"), 512)
			writeBytes(t, filepath.Join(dir, "sub", "b.flac"), 512)
			return dir
		}},
		{"part-and-final", func(t *testing.T, dir string) string {
			writeBytes(t, filepath.Join(dir, "a.mp3.part"), 512)
			writeBytes(t, filepath.Join(dir, "a.mp3"), 512)
			return dir
		}},
		{"zero-byte", func(t *testing.T, dir string) string {
			writeBytes(t, filepath.Join(dir, "empty.mp3"), 0)
			return dir
		}},
		{"symlink-file", func(t *testing.T, dir string) string {
			if err := os.Symlink(extFile, filepath.Join(dir, "link.mp3")); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"symlink-dir", func(t *testing.T, dir string) string {
			if err := os.Symlink(outside, filepath.Join(dir, "nested")); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"symlink-root", func(t *testing.T, dir string) string {
			link := filepath.Join(t.TempDir(), "stage-link")
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			return link + "/"
		}},
		{"fifo", func(t *testing.T, dir string) string {
			if err := syscall.Mkfifo(filepath.Join(dir, "pipe.mp3"), 0o600); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"hard-link", func(t *testing.T, dir string) string {
			if err := os.Link(extFile, filepath.Join(dir, "hard.mp3")); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"too many entries", func(t *testing.T, dir string) string {
			writeBytes(t, filepath.Join(dir, "a.mp3"), 512)
			for i := 0; i < 256; i++ {
				writeBytes(t, filepath.Join(dir, fmt.Sprint(i)), 1)
			}
			return dir
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := tc.setup(t, t.TempDir())
			watchStageGrowth(context.Background(), root, func(n int64) { t.Errorf("unexpected size %d", n) })()
		})
	}
}
