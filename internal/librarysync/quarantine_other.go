//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !dragonfly

package librarysync

import (
	"context"
	"fmt"
)

func quarantineEntriesPlatform(context.Context, *Library, []QuarantineEntry) ([]QuarantineResult, error) {
	return nil, fmt.Errorf("library quarantine is unavailable on this operating system")
}
