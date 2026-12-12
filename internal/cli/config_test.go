package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
)

func TestEditorPreservesV2Document(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := fmt.Sprintf(`# Download settings
version: 2
defaults:
  threads: 2 # workers
  state_dir: %q
  deemix: {bitrate_kbps: 320}
  scdl: {name_format: "{title} [{id}]"}
sources:
  - id: likes
    url: https://soundcloud.com/example/likes
    type: soundcloud
    target_dir: /music/likes
    adapter:
      kind: scdl
      playlist_name_format: "{playlist[title]}_{title}"
      extra_args: [-f, --yt-dlp-args, --no-overwrites]
  # APPEND-ONLY
  - id: protected
    type: soundcloud
    url: https://soundcloud.com/example/sets/set
    target_dir: /music/set
    sync: {append_only: true} # never remove
    adapter: {kind: scdl}
`, filepath.Join(dir, "state"))
	if err := os.WriteFile(path, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	editor := newTUIConfigEditorModel(&AppContext{Opts: GlobalOptions{ConfigPath: path}})
	editor.defaults.Threads = 4
	preview, err := editor.reviewPreviewYAML()
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := editor.performSave()
	if saved.saveErr != nil || saved.saveResult == nil {
		t.Fatal(saved.saveErr, saved.validationProblems)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != strings.Replace(raw, "threads: 2", "threads: 4", 1) || string(data) != strings.Join(preview, "\n")+"\n" {
		t.Fatalf("unexpected edit:\n%s", data)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	cfg, err := config.LoadSingleFile(path)
	if err != nil || cfg.Version != 2 || !cfg.Sources[1].Sync.AppendOnly {
		t.Fatal(err, cfg)
	}
}

func TestMigrateConfigCommand(t *testing.T) {
	t.Setenv("UDL_CONFIG", "")
	path := filepath.Join(t.TempDir(), "example.yaml")
	raw := `version: 1
sources:
  - {id: list, type: spotify, url: https://open.spotify.com/playlist/list, target_dir: /music, adapter: {kind: deemix, extra_args: [--bitrate, "320"]}}
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args             []string
		answer           string
		wantErr, applied bool
	}{
		{[]string{}, "", true, false},
		{[]string{"-c", path}, "", false, false},
		{[]string{"-c", path, "--apply", "--no-input"}, "yes", true, false},
		{[]string{"-c", path, "--apply", "--dry-run"}, "yes", true, false},
		{[]string{"-c", path, "--apply"}, "no", false, false},
		{[]string{"-c", path, "--apply"}, "yes", false, true},
	} {
		var out bytes.Buffer
		root := newRootCommand(&AppContext{IO: IOStreams{In: strings.NewReader(test.answer + "\n"), Out: &out, ErrOut: &out}})
		root.SetArgs(append([]string{"config", "migrate"}, test.args...))
		err := root.Execute()
		if (err != nil) != test.wantErr {
			t.Fatalf("%v: %v", test.args, err)
		}
		if err == nil && !strings.Contains(out.String(), "list: deemix 320 kbps -> deemix 320 kbps") {
			t.Fatal(out.String())
		}
		data, err := os.ReadFile(path)
		if err != nil || test.applied != strings.Contains(string(data), "version: 2") {
			t.Fatal(err, string(data))
		}
	}
}
