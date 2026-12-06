package auth

import (
	"os"
	"path/filepath"
	"strings"
)

func readSystemdCredential(getenv func(string) string, name string) string {
	dir := getenv("CREDENTIALS_DIRECTORY")
	if !filepath.IsAbs(dir) {
		return ""
	}
	value, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(value))
}
