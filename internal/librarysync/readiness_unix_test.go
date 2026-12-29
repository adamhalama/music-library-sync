//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package librarysync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReceiveAppendOnlyPermissionsUnderUmask077(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rootMode   os.FileMode
		wantDir    os.FileMode
		wantFile   os.FileMode
		wantSetgid bool
	}{
		{"root 0755", 0o755, 0o755, 0o644, false},
		{"root 0750", 0o750, 0o750, 0o640, false},
		{"root 2750 setgid", 0o750 | os.ModeSetgid, 0o750, 0o640, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseLocalConfig(t)
			if err := os.Chmod(cfg.LibrarySync.Root, tc.rootMode); err != nil {
				t.Fatal(err)
			}
			if tc.wantSetgid {
				info, err := os.Stat(cfg.LibrarySync.Root)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode()&os.ModeSetgid == 0 {
					t.Skip("filesystem does not preserve setgid on directories")
				}
			}
			oldMask := unix.Umask(0o077)
			defer unix.Umask(oldMask)

			req := ReceiveRequest{
				RelativePath: "archive/nested/sub/track.mp3",
				SHA256:       sumBytes([]byte("audio-data")),
				Size:         int64(len("audio-data")),
				ProviderID:   "701",
			}
			res, err := ReceiveAppendOnly(context.Background(), cfg, "archive", req, strings.NewReader("audio-data"))
			if err != nil || res.RecordedID != "701" {
				t.Fatalf("ReceiveAppendOnly = %+v, %v", res, err)
			}

			filePath := filepath.Join(cfg.LibrarySync.Root, "archive/nested/sub/track.mp3")
			fileInfo, err := os.Stat(filePath)
			if err != nil {
				t.Fatal(err)
			}
			if fileInfo.Mode()&os.ModeSetgid != 0 || fileInfo.Mode().Perm() != tc.wantFile {
				t.Errorf("file mode = %v (%04o), want %04o without setgid", fileInfo.Mode(), fileInfo.Mode().Perm(), tc.wantFile)
			}
			for _, relDir := range []string{"archive", "archive/nested", "archive/nested/sub"} {
				dirInfo, err := os.Stat(filepath.Join(cfg.LibrarySync.Root, relDir))
				if err != nil {
					t.Fatal(err)
				}
				if (dirInfo.Mode()&os.ModeSetgid != 0) != tc.wantSetgid {
					t.Errorf("dir %q setgid = %v, want %v (mode %v)", relDir, dirInfo.Mode()&os.ModeSetgid != 0, tc.wantSetgid, dirInfo.Mode())
				}
				if dirInfo.Mode().Perm() != tc.wantDir {
					t.Errorf("dir %q mode = %04o, want %04o", relDir, dirInfo.Mode().Perm(), tc.wantDir)
				}
			}
		})
	}
}
