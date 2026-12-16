//go:build !darwin && !linux

package navidrome

import (
	"errors"
	"os"
)

func lock(*os.File) error { return errors.New("Navidrome export requires macOS or Linux") }
