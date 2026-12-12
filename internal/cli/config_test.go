package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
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

func TestSetupRoutesBrokenYAMLToConfirmedReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.yaml")
	if err := os.WriteFile(path, []byte("version: [oops"), 0600); err != nil {
		t.Fatal(err)
	}
	root := newTUIRootModel(&AppContext{Opts: GlobalOptions{ConfigPath: path}}, false)
	if root.screen != tuiScreenConfigEditor || root.configModel.parseErr == nil {
		t.Fatal("expected config editor recovery")
	}
	editor, _ := root.configModel.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if editor.modal == nil || editor.modal.Kind != tuiConfigEditorModalReset {
		t.Fatal("expected reset confirmation")
	}
	editor, _ = editor.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	editor.defaults.StateDir = filepath.Join(t.TempDir(), "state")
	editor.addSource()
	saved, _ := editor.performSave()
	if saved.saveErr != nil || saved.saveResult == nil {
		t.Fatal(saved.saveErr, saved.validationProblems)
	}
	if _, err := config.LoadSingleFile(path); err != nil {
		t.Fatal(err)
	}
}

func TestAdapterChangeClearsIncompatibleSettings(t *testing.T) {
	for _, kind := range []string{"spotdl", "scdl-freedl"} {
		state := tuiConfigEditorSourceState{}
		state.Source.Type = config.SourceTypeSpotify
		if kind == "scdl-freedl" {
			state.Source.Type = config.SourceTypeSoundCloud
		}
		state.Source.Adapter.Kind = kind
		state.Source.Adapter.BitrateKbps = new(int)
		state.Source.Adapter.NameFormat = new(string)
		state.normalizeInteractiveCompatibility()
		if state.Source.Adapter.BitrateKbps != nil || state.Source.Adapter.NameFormat != nil {
			t.Fatal(state)
		}
	}
}

func TestAdapterChangeClearsEngineArguments(t *testing.T) {
	state := tuiConfigEditorSourceState{Source: config.Source{
		Type:    config.SourceTypeSoundCloud,
		Adapter: config.AdapterSpec{Kind: "scdl", ExtraArgs: []string{"--no-overwrites"}},
	}}
	state.changeAdapterKind("scdl-freedl")
	if len(state.Source.Adapter.ExtraArgs) != 0 {
		t.Fatalf("expected adapter arguments to be cleared, got %v", state.Source.Adapter.ExtraArgs)
	}
}

func TestUnsupportedVersionCanBeRecovered(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "version: 3\ndefaults:\n  state_dir: " + filepath.Join(t.TempDir(), "state") + "\nsources:\n  - id: likes\n    type: soundcloud\n    enabled: true\n    target_dir: /tmp/music\n    url: https://soundcloud.com/example\n    adapter:\n      kind: scdl\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTUIConfigEditorModel(&AppContext{Opts: GlobalOptions{ConfigPath: path}})
	if m.version != 3 || len(m.validationProblems) == 0 {
		t.Fatalf("expected unsupported version validation, got version=%d problems=%v", m.version, m.validationProblems)
	}
	m.phase = tuiConfigEditorPhaseDefaults
	m.defaultsCursor = 0
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.version != 2 || len(m.validationProblems) != 0 {
		t.Fatalf("expected version recovery, got version=%d problems=%v", m.version, m.validationProblems)
	}
}

func TestEditorLabelsProjectTarget(t *testing.T) {
	dir := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	if err := os.WriteFile("udl.yaml", []byte("version: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTUIConfigEditorModel(&AppContext{})
	if m.targetKind != tuiConfigEditorTargetProject {
		t.Fatalf("expected project target, got %q", m.targetKind)
	}
}

func TestInitSelectsExistingProject(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("UDL_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	if err := os.WriteFile("udl.yaml", []byte("version: 2"), 0600); err != nil {
		t.Fatal(err)
	}
	root := newRootCommand(&AppContext{})
	root.SetArgs([]string{"init", "--no-input"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "udl.yaml") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "xdg")); !os.IsNotExist(err) {
		t.Fatal("init created second config")
	}
}
