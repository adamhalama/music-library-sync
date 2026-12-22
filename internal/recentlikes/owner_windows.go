package recentlikes

import "os"

// Windows file modes do not describe who can read a file, so nothing passes.
func private(os.FileInfo) bool { return false }
