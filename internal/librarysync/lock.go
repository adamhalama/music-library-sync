package librarysync

import (
	"context"
	"fmt"
	"os"
	"time"
)

func waitLock(ctx context.Context, file *os.File, onWait func(string)) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("waiting for lock %q: %w", file.Name(), err)
	}
	for {
		acquired, err := tryLock(file)
		if err != nil {
			return fmt.Errorf("lock %q: %w", file.Name(), err)
		}
		if acquired {
			return nil
		}
		if onWait != nil {
			onWait(fmt.Sprintf("Waiting for another process to release %q", file.Name()))
			onWait = nil
		}
		if err := pause(ctx, 200*time.Millisecond); err != nil {
			return fmt.Errorf("waiting for lock %q: %w", file.Name(), err)
		}
	}
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
