package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const exampleV1 = `# Managed library
version: 1
defaults:
  archive_file: old.txt
  state_dir: %q
sources:
  - id: likes
    target_dir: /music/likes
    type: soundcloud
    url: https://soundcloud.com/example/likes?secret=hidden
    adapter: {kind: scdl, extra_args: [--yt-dlp-args, --no-overwrites]}
  # APPEND-ONLY
  - id: protected
    type: soundcloud
    target_dir: /music/set
    url: https://soundcloud.com/example/sets/set
    state_file: set.sync.scdl
    sync: {append_only: true, download_order: oldest_first} # never remove
    adapter: {kind: scdl}
  - id: streaming
    type: spotify
    target_dir: /music/stream
    url: https://open.spotify.com/playlist/list
    state_file: old.sync.spotdl
    adapter:
      kind: deemix
      extra_args:
        - --bitrate # bitrate comment
        - "320"
  - id: legacy
    type: spotify
    target_dir: /music/old
    url: https://open.spotify.com/playlist/old
    adapter: {kind: spotdl, extra_args: [--headless]}
`

func TestStrictConfig(t *testing.T) {
	for _, version := range []int{1, 2} {
		for input, want := range map[string]string{
			"sorces: []":                             "sorces",
			"sources: [{sync: {append_onyl: true}}]": "append_onyl",
			"sources: [{sync: {append_only: true, append_only: false}}]": "already defined",
			"defaults: {deemix: {bitrate: 320}}":                         "bitrate",
			"sources: [{adapter: {playlist_name: abc}}]":                 "playlist_name",
			"rekordbox: {playlist_sync: {jobs: [{unknown: x}]}}":         "unknown",
			"sources: []\n---\nsources: []":                              "one YAML document",
		} {
			_, err := ParseSingleFile("fixture", []byte(fmt.Sprintf("version: %d\n%s\n", version, input)))
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "fixture") {
				t.Errorf("v%d %s: %v", version, input, err)
			}
		}
	}
}

func TestDownloadSettings(t *testing.T) {
	cfg, err := ParseSingleFile("fixture", []byte(`version: 2
defaults:
  scdl: {name_format: "{title} [{id}]", playlist_name_format: "{playlist[title]}_{title}"}
sources:
  - {id: list, type: soundcloud, target_dir: /tmp/list, url: https://soundcloud.com/a, adapter: {name_format: "{user[username]} - {title}"}}
  - {id: other, type: spotify, target_dir: /tmp/other, url: https://open.spotify.com/a, adapter: {kind: deemix, bitrate_kbps: 128}}
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
	names := cfg.Sources[0].NameFormats(cfg.Defaults)
	if *names.NameFormat != "{user[username]} - {title}" || *names.PlaylistNameFormat != "{playlist[title]}_{title}" {
		t.Fatal(names)
	}
	if cfg.Sources[1].Adapter.Bitrate(cfg.Defaults) != 128 || (AdapterSpec{}).Bitrate(cfg.Defaults) != 320 {
		t.Fatal("missing override or implicit default")
	}
	for _, invalid := range []string{"", "../{title}", "{unknown}{title}", "%(id)s", "{title}\n", "{title}\\path", "--{title}", "{title}$HOME", "{playlist[title]}"} {
		cfg.Defaults.SCDL.NameFormat = &invalid
		if Validate(cfg) == nil {
			t.Errorf("accepted name %q", invalid)
		}
	}
	cfg.Defaults.SCDL.NameFormat = nil
	for _, change := range []func(*Config){
		func(c *Config) { c.Version = 1 },
		func(c *Config) { c.Version = 3 },
		func(c *Config) { c.Sources[0].Sync.AppendOnly = true },
		func(c *Config) { c.Sources[0].Adapter.BitrateKbps = new(int); *c.Sources[0].Adapter.BitrateKbps = 320 },
		func(c *Config) { c.Sources[1].Adapter.NameFormat = names.NameFormat },
		func(c *Config) { c.Defaults.Deemix.BitrateKbps = new(int) },
		func(c *Config) { c.Sources[1].Adapter.ExtraArgs = []string{"--bitrate=320"} },
		func(c *Config) { c.Sources[1].Adapter.ExtraArgs = []string{"-b", "320"} },
		func(c *Config) { c.Sources[0].Adapter.ExtraArgs = []string{"--playlist-name-format={title}"} },
		func(c *Config) { c.Sources[0].Adapter.ExtraArgs = []string{"--original-name"} },
	} {
		test := cfg
		test.Sources = append([]Source{}, cfg.Sources...)
		change(&test)
		if Validate(test) == nil {
			t.Errorf("accepted invalid settings: %+v", test)
		}
	}
}

func TestConfigMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	old := fmt.Sprintf(exampleV1, filepath.Join(dir, "state"))
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, confirm := range []func() (bool, error){nil, func() (bool, error) { return false, nil }} {
		out.Reset()
		if err := MigrateV2(path, true, &out, confirm); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 || readConfigTest(t, path) != old {
			t.Fatal("preview or rejection changed files")
		}
		for _, want := range []string{"likes: scdl.cfg names -> track {title} [{id}]", "protected: append-only", "streaming: deemix 320 kbps -> deemix 320 kbps", "legacy: spotdl -> spotdl"} {
			if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "hidden") {
				t.Fatal(out.String())
			}
		}
	}
	out.Reset()
	if err := MigrateV2(path, true, &out, func() (bool, error) { return strings.Contains(out.String(), "append-only"), nil }); err != nil {
		t.Fatal(err)
	}
	backups, _ := filepath.Glob(path + ".v1.bak-*")
	if len(backups) != 1 || readConfigTest(t, backups[0]) != old {
		t.Fatal("missing or changed backup")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatal("unexpected state or temp files", entries)
	}
	raw := readConfigTest(t, path)
	for _, want := range []string{"# Managed library", "# APPEND-ONLY", "# never remove", "# bitrate comment", "--no-overwrites", "bitrate_kbps: 320"} {
		if strings.Count(raw, want) != 1 {
			t.Errorf("expected %q once:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "--bitrate") {
		t.Fatal("legacy bitrate survived")
	}
	before, _ := ParseSingleFile(path, []byte(old))
	after, err := LoadSingleFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before.Sources[2].Adapter.ExtraArgs = []string{}
	if !reflect.DeepEqual(before.Sources, after.Sources) || after.Version != 2 || after.Sources[1].NameFormats(after.Defaults) != (SCDLNames{}) || *after.Sources[0].NameFormats(after.Defaults).NameFormat != "{title} [{id}]" || *after.Sources[0].NameFormats(after.Defaults).PlaylistNameFormat != "{playlist[title]}_{title} [{id}]" {
		t.Fatalf("unexpected changes: %s", raw)
	}
	if err := MigrateV2(path, false, io.Discard, nil); err == nil {
		t.Fatal("accepted second migration")
	}
}

func readConfigTest(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("expected private file %s: %v %v", path, info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestConfigMigrationRefusesStalePreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := fmt.Sprintf(exampleV1, "/tmp/state")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	edited := raw + "# edited\n"
	err := MigrateV2(path, false, io.Discard, func() (bool, error) { return true, os.WriteFile(path, []byte(edited), 0600) })
	if err == nil || !strings.Contains(err.Error(), "changed") || readConfigTest(t, path) != edited {
		t.Fatal(err)
	}
}

func TestConfigMigrationNonDefaultBitrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := strings.Replace(fmt.Sprintf(exampleV1, "/tmp/state"), "        - --bitrate # bitrate comment\n        - \"320\"", "        - -b=128\n        - --portable # portable", 1)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateV2(path, false, io.Discard, func() (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	result := readConfigTest(t, path)
	if !strings.Contains(result, "bitrate_kbps: 128") || !strings.Contains(result, "--portable # portable") || strings.Contains(result, "name_format") {
		t.Fatal(result)
	}
}

func TestEditorReservesUnchangedIDsBeforeMatchingRenames(t *testing.T) {
	raw := []byte("version: 2\nsources:\n  - id: first # first comment\n  - id: second # second comment\n")
	before, err := ParseSingleFile("test", raw)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.Sources = []Source{before.Sources[1], before.Sources[0]}
	after.Sources[0].ID = "renamed"
	data, err := editYAML(raw, before, after, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "id: renamed # second comment\n  - id: first # first comment") {
		t.Fatal(string(data))
	}
}

func TestMigrationPreservesLegacyNameOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := strings.Replace(fmt.Sprintf(exampleV1, "/tmp/state"), "[--yt-dlp-args, --no-overwrites]", `[--name-format, "{title}", "--playlist-name-format={playlist[title]}_{title}", --yt-dlp-args, --no-overwrites]`, 1)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := MigrateV2(path, true, &out, func() (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadSingleFile(path)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Sources[0].Adapter
	if *a.NameFormat != "{title}" || *a.PlaylistNameFormat != "{playlist[title]}_{title}" || strings.Join(a.ExtraArgs, " ") != "--yt-dlp-args --no-overwrites" || strings.Count(out.String(), "track {title}, playlist {playlist[title]}_{title}") != 2 {
		t.Fatal(a, out.String())
	}
}

func TestConfigRejectsFractionalSettings(t *testing.T) {
	for _, input := range []string{"version: 2.5", "defaults: {deemix: {bitrate_kbps: 320.5}}", "sources: [{adapter: {bitrate_kbps: 128.2}}]"} {
		if _, err := ParseSingleFile("test", []byte(input)); err == nil || !strings.Contains(err.Error(), "integer") {
			t.Fatal(input, err)
		}
	}
}
