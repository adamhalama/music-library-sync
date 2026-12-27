//go:build darwin || linux

package recentlikes

import (
	"errors"
	"fmt"
	"syscall"
)

func checkBatchSpace(cfg settings) error {
	return checkBatchVolumes(cfg, syscall.Statfs)
}

func checkBatchVolumes(cfg settings, statfs func(string, *syscall.Statfs_t) error) error {
	if len(cfg.History.LibraryRoots) != 1 {
		return errors.New("batch requires exactly one library root")
	}
	for _, dir := range []string{cfg.HoldingDir, cfg.History.LibraryRoots[0]} {
		var stat syscall.Statfs_t
		if err := statfs(dir, &stat); err != nil {
			return fmt.Errorf("check free space on %q: %w", dir, err)
		}
		if stat.Bsize <= 0 || int64(stat.Bavail) < 0 {
			return fmt.Errorf("invalid free space reported for %q", dir)
		}
		// Round up the required block count without multiplying filesystem totals.
		const minimum = 1 << 30
		if stat.Bavail < 1+(minimum-1)/uint64(stat.Bsize) {
			return fmt.Errorf("less than 1 GiB available on %q", dir)
		}
	}
	return nil
}
