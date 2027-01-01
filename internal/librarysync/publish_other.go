//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !dragonfly

package librarysync

import (
	"context"
	"fmt"
	"io"
)

func publishTrackPlatform(context.Context, string, string, []string, []string, string) (bool, error) {
	return false, fmt.Errorf("verified track publishing is unavailable on this operating system")
}

func verifyPublishedFile(context.Context, string, string, string, string) error {
	return fmt.Errorf("verified track publishing is unavailable on this operating system")
}

func receiveAppendOnlyPlatform(context.Context, *Library, appendFolder, ReceiveRequest, string, io.Reader) (RecordResult, error) {
	return RecordResult{}, fmt.Errorf("append-only receive is unavailable on this operating system")
}
