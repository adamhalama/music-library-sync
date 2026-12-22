package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
)

func TestImportLikesPreviewAndUsage(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	write := func(name, body string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	python := write("python", `#!/bin/sh
if [ "$1" = "-c" ]; then
  printf 'test-version\n'
  exit 0
fi
IFS= read -r request
case "$request" in
  *'"op":"reserved_import_inspect"'*) printf '{"library_id":"1","contents":[],"taken":[]}\n';;
  *) exit 1;;
esac
`, 0o700)
	cfg := write("config.yaml", fmt.Sprintf(`version: 1
defaults:
  state_dir: %[1]s/state
sources:
  - id: soundcloud-likes
    type: soundcloud
    target_dir: %[1]s/music
    url: https://soundcloud.com/listener/likes
    state_file: likes.scdl
    adapter: {kind: scdl}
`, root), 0o600)
	rb := write("rekordbox.yaml", fmt.Sprintf("version: 1\ndefaults:\n  db_dir: %[1]s/rb\n  python_bin: %[2]s\n  backup_dir: %[1]s/backups\n", root, python), 0o600)
	write("music/one.mp3", "audio", 0o600)
	write("state/likes.scdl", "soundcloud 11 one.mp3\n", 0o600)
	write("state/likes.scdl.verified.json", fmt.Sprintf(`{"url":"https://soundcloud.com/listener/likes","library":"/srv","order":["11"],"files":{"11":{"path":"one.mp3","sha256":"%x","size":5,"isrc":""}}}`, sha256.Sum256([]byte("audio"))), 0o600)
	a := engine.LikesApproval{Version: 1, SourceID: engine.LikesSourceID, URL: "https://soundcloud.com/listener/likes", Library: "/srv", Revision: strings.Repeat("a", 64),
		Feed: []string{"12", "11"}, Tracks: []engine.ApprovedLike{{SoundCloudID: "11", Position: 2}, {SoundCloudID: "12", Position: 1}}}
	data, _ := json.Marshal(a)
	a.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
	data, _ = json.Marshal(a)
	approval := write("approval.json", string(data), 0o600)
	t.Setenv("PATH", filepath.Join(root, "no-tools")) // Tags come from the filename.

	run := func(args ...string) (int, string, error) {
		var out, errOut bytes.Buffer
		cmd := newRootCommand(&AppContext{IO: IOStreams{In: strings.NewReader(""), Out: &out, ErrOut: &errOut}})
		cmd.SetArgs(append([]string{"--config", cfg, "--rekordbox-config", rb, "rekordbox", "import-likes"}, args...))
		err := cmd.Execute()
		return mapExitCode(err), out.String() + errOut.String(), err
	}
	code, out, err := run("--approval", approval, "--dry-run")
	if code != exitcode.Success || !strings.Contains(out, "one.mp3") || !strings.Contains(out, "Rekordbox: "+filepath.Join(root, "rb")+"\n") || !strings.Contains(out, "Import: 1  recover: 0  waiting: 1") || !strings.Contains(out, "Dry run: no dates reserved") {
		t.Fatalf("%d %v\n%s", code, err, out)
	}
	code, out, err = run("--approval", approval, "--dry-run", "--json")
	var preview struct {
		DryRun bool `json:"dry_run"`
		Plan   struct {
			NewBatch bool             `json:"new_batch"`
			Rows     []map[string]any `json:"rows"`
		} `json:"plan"`
	}
	if code != exitcode.Success || json.Unmarshal([]byte(out), &preview) != nil || !preview.DryRun || !preview.Plan.NewBatch || len(preview.Plan.Rows) != 2 || preview.Plan.Rows[1]["outcome"] != "waiting" {
		t.Fatalf("%d %v\n%s", code, err, out)
	}
	for _, args := range [][]string{
		{"--approval", approval, "--no-input"},
		{"--approval", approval, "--skip", "11"},
		{"--skip", "11", "--restore", "11"},
		{"--skip", ""},
		{"--skip", "11"},
		{"--dry-run"},
		{"--approval", approval, "--created-at", "2020-01-01"},
		{"--approval", approval, "--rekordbox-db-dir", root},
		{"some-other-source"},
	} {
		if code, out, err := run(args...); err == nil {
			t.Fatalf("%v succeeded: %d %s", args, code, out)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(root, "state")); err != nil || len(entries) > 3 {
		t.Fatalf("refused runs saved reservations: %v %v", entries, err)
	}
}

func TestSaveApprovalNeedsAnExplicitLikesSelection(t *testing.T) {
	for _, args := range [][]string{
		{"publish", engine.LikesSourceID, "--save-approval"},
		{"publish", "spotify-list", "--selection-stdin", "--save-approval"},
		{"discover", engine.LikesSourceID, "--save-approval"},
		{"retry-playback", engine.LikesSourceID, "--save-approval"},
	} {
		if code, _, _, err := runLibraryCLI(filepath.Join(t.TempDir(), "config.yaml"), "", args...); err == nil || code == exitcode.Success {
			t.Fatalf("%v accepted", args)
		}
	}
}
