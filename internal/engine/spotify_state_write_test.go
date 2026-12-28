//go:build linux || darwin

package engine

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSpotifyBackfillInterruptedWrite(t *testing.T) {
	entries := []spotifyStateBackfillEntry{{ID: "1abc234def"}, {ID: "2abc234def", DisplayName: strings.Repeat("x", 4096)}}
	var state spotifySyncState
	// Limit only the child so the temporary file accepts the first entry
	// and part of the second before the kernel refuses further writes.
	if os.Getenv("UDL_TEST_LIMITED_SPOTIFY_STATE") == "1" {
		const path = "state"
		signal.Ignore(syscall.SIGXFSZ)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1024, Max: 1024}); err != nil {
			t.Fatal(err)
		}
		n, err := appendSpotifyStateBackfillEntries(path, entries, &state)
		if n != 0 || !errors.Is(err, syscall.EFBIG) || state.KnownIDs != nil || state.Entries != nil {
			t.Fatal(n, err, state)
		}
		return
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	if err := os.WriteFile(path, []byte("# original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSpotifyBackfillInterruptedWrite$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "UDL_TEST_LIMITED_SPOTIFY_STATE=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "# original\n" {
		t.Fatal(string(data), err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	if n, err := appendSpotifyStateBackfillEntries(path, entries, &state); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
