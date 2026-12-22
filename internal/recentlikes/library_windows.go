//go:build windows

package recentlikes

import "os"

func fileLinkCount(os.FileInfo) (uint64, bool) { return 0, false }
