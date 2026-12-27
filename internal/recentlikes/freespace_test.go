//go:build darwin || linux

package recentlikes

import (
	"errors"
	"strings"
	"syscall"
	"testing"
)

func TestBatchFreeSpace(t *testing.T) {
	cfg := settings{HoldingDir: "holding", History: historySettings{LibraryRoots: []string{"library"}}}
	for _, low := range []string{"holding", "library", ""} {
		err := checkBatchVolumes(cfg, func(dir string, stat *syscall.Statfs_t) error {
			stat.Bsize = 4096
			stat.Bavail = 1 << 18 // Exactly 1 GiB.
			if dir == low {
				stat.Bavail--
			}
			return nil
		})
		if low == "" && err != nil {
			t.Fatal(err)
		}
		if low != "" && (err == nil || !strings.Contains(err.Error(), low)) {
			t.Fatalf("expected low space on %s, got %v", low, err)
		}
	}
	failure := errors.New("lookup failed")
	if err := checkBatchVolumes(cfg, func(string, *syscall.Statfs_t) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("expected lookup failure, got %v", err)
	}
}
