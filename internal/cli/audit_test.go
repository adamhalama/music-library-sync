package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditSpotifyCommand(t *testing.T) {
	root := t.TempDir()
	t.Setenv("UDL_STATE_DIR", root)
	path := filepath.Join(root, "config.yaml")
	cfg := fmt.Sprintf(`version: 2
sources:
  - id: songs
    type: spotify
    enabled: false
    url: https://open.spotify.com/playlist/playlistID
    target_dir: %q
    adapter: {kind: deemix}
  - id: other
    type: soundcloud
    url: https://soundcloud.com/artist
    target_dir: %q
    adapter: {kind: scdl}
`, root, filepath.Join(root, "absent"))
	for name, data := range map[string]string{
		path: cfg, filepath.Join(root, "songs.sync.spotify"): "0000000001\tpath=Song.mp3\n0000000002\ttitle=Missing\n",
		filepath.Join(root, "Song.mp3"): "audio",
	} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		cmd := newRootCommand(&AppContext{IO: IOStreams{Out: &out}})
		cmd.SetArgs(append([]string{"audit", "spotify", "--config", path}, args...))
		return cmd.Execute()
	}
	if err := run(); err != nil || !strings.Contains(out.String(), "[songs] missing 0000000002") ||
		strings.Contains(out.String(), "0000000001") || !strings.Contains(out.String(), "2 records, 1 present, 1 missing") {
		t.Fatalf("audit: %v, %s", err, out.String())
	}
	if err := run("--source", "songs", "--json", "--verbose"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[2], `"total":2`) {
		t.Fatalf("expected two rows and summary, got %s", out.String())
	}
	for _, line := range lines {
		if !json.Valid([]byte(line)) || !strings.Contains(line, `"source_id":"songs"`) || strings.Contains(line, root) {
			t.Fatalf("unexpected JSON output: %s", line)
		}
	}
	for _, args := range [][]string{{"--source", "other"}, {"--source", "unknown"}, {"--apply"}} {
		if err := run(args...); err == nil || out.Len() != 0 {
			t.Fatalf("unexpected audit for %v: %v, %s", args, err, out.String())
		}
	}
}
