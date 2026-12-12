package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

const (
	migrationOldTrack = "AAAAAAAAAAAAAAAAAAAAAA"
	migrationNewTrack = "BBBBBBBBBBBBBBBBBBBBBB"
	migrationPlaylist = "CCCCCCCCCCCCCCCCCCCCCC"
)

type spotifyMigrationFixture struct {
	root, configPath, legacyPath, newPath, mediaPath string
	original                                         string
	deps                                             spotifyMigrationDependencies
}

func newSpotifyMigrationFixture(t *testing.T) spotifyMigrationFixture {
	t.Helper()
	t.Setenv("UDL_STATE_DIR", "")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(root, "music")
	state := filepath.Join(root, "state")
	for _, dir := range []string{media, state} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f := spotifyMigrationFixture{
		root: root, configPath: filepath.Join(root, "config.yaml"), legacyPath: filepath.Join(state, "example.sync.spotdl"),
		newPath: filepath.Join(state, "example.sync.spotify"), mediaPath: filepath.Join(media, "A + B.mp3"),
	}
	f.original = fmt.Sprintf(`# Config header
version: 1
defaults:
  state_dir: %q # state location
sources:
  - id: example # selected source
    type: spotify
    enabled: true
    target_dir: %q
    url: https://open.spotify.com/playlist/%s
    state_file: 'example.sync.spotdl' # legacy pointer
    adapter:
      kind: spotdl # adapter choice
      extra_args: # adapter arguments
        - --headless # used during OAuth
        - --print-errors
  - id: unrelated # keep this source
    type: soundcloud
    enabled: false
    target_dir: %q
    url: https://soundcloud.com/example/likes
    state_file: unrelated.sync.scdl
    sync:
      append_only: true
    adapter:
      kind: scdl
`, state, media, migrationPlaylist, media)
	writeMigrationTestFile(t, f.configPath, f.original)
	writeMigrationTestFile(t, f.legacyPath, `{"songs":[{"song_id":"`+migrationOldTrack+`","name":"Already here","artist":"Artist"}]}`)
	writeMigrationTestFile(t, f.mediaPath, "audio")
	f.deps = spotifyMigrationDependencies{
		enumerate: func(_ context.Context, id string) ([]spotifyRemoteTrack, error) {
			if id != migrationPlaylist {
				t.Fatalf("enumerated unexpected playlist %s", id)
			}
			return []spotifyRemoteTrack{
				{ID: migrationOldTrack, Title: "Already\u00a0here", Artist: "Artist", Duration: time.Minute},
				{ID: migrationNewTrack, Title: "Nouvelle\u00a0arrivée", Artist: "Artist", Duration: time.Minute},
			}, nil
		},
		lookup: func(_ context.Context, id string) spotifyMigrationTags {
			t.Fatalf("unnecessary metadata lookup for %s", id)
			return spotifyMigrationTags{}
		},
		readTags: func(_ context.Context, path string) (spotifyMigrationLocal, error) {
			if path != f.mediaPath {
				t.Fatalf("unexpected audio path %s", path)
			}
			return spotifyMigrationLocal{ID: migrationOldTrack}, nil
		},
		now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC) },
	}
	return f
}

func writeMigrationTestFile(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readMigrationTestFile(t *testing.T, path string) string {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(payload)
}

func migrationTestSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			out[path] = readMigrationTestFile(t, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSpotifyMigrationDryRunWritesNothing(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	before := migrationTestSnapshot(t, f.root)
	var output bytes.Buffer
	if err := migrateSpotDLToDeemix(context.Background(), f.configPath, []string{"example"}, false, &output, f.deps); err != nil {
		t.Fatal(err)
	}
	if after := migrationTestSnapshot(t, f.root); !reflect.DeepEqual(before, after) {
		t.Fatalf("dry run changed files: before %+v after %+v", before, after)
	}
	if !strings.Contains(output.String(), "remote=2 matched by ID=1 ISRC=0 tags=0 new=1 unmatched local=0") ||
		!strings.Contains(output.String(), `New "Artist - Nouvelle arrivée"`) {
		t.Fatalf("unexpected dry run: %s", &output)
	}
}

func TestSpotifyMigrationApplySeedsStateAndPreservesConfig(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	staged := filepath.Join(filepath.Dir(f.mediaPath), ".udl-stage-example-test", "nested")
	if err := os.MkdirAll(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	writeMigrationTestFile(t, filepath.Join(staged, "Nouvelle arrivée.mp3"), "unpublished")
	legacy := readMigrationTestFile(t, f.legacyPath)
	var output bytes.Buffer
	if err := migrateSpotDLToDeemix(context.Background(), f.configPath, []string{"example"}, true, &output, f.deps); err != nil {
		t.Fatal(err)
	}
	gotState := readMigrationTestFile(t, f.newPath)
	if want := migrationOldTrack + "\ttitle=Artist+-+Already%C2%A0here\tpath=A+%2B+B.mp3\n"; gotState != want {
		t.Fatalf("seeded state %q, want %q", gotState, want)
	}
	edited := readMigrationTestFile(t, f.configPath)
	last := -1
	for _, comment := range []string{"# Config header", "# state location", "# selected source", "# legacy pointer", "# adapter choice", "# adapter arguments", "# used during OAuth", "# keep this source"} {
		index := strings.Index(edited, comment)
		if index <= last {
			t.Fatalf("comment %q missing or out of order:\n%s", comment, edited)
		}
		last = index
	}
	after, err := config.LoadSingleFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Sources[0].StateFile != "example.sync.spotify" || after.Sources[0].Adapter.Kind != "deemix" ||
		!slices.Equal(after.Sources[0].Adapter.ExtraArgs, []string{"--bitrate", "320"}) || after.Sources[1].ID != "unrelated" ||
		after.Sources[1].Adapter.Kind != "scdl" || !after.Sources[1].Sync.AppendOnly {
		t.Fatalf("unexpected config change: %+v", after)
	}
	before, err := config.ParseSingleFile(f.configPath, []byte(f.original))
	if err != nil {
		t.Fatal(err)
	}
	before.Sources[0].StateFile = "example.sync.spotify"
	before.Sources[0].Adapter = config.AdapterSpec{Kind: "deemix", ExtraArgs: []string{"--bitrate", "320"}}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("config changed outside migration fields: %+v", after)
	}
	stamp := ".bak.20260102T030405.000000006Z"
	if readMigrationTestFile(t, f.configPath+stamp) != f.original ||
		readMigrationTestFile(t, f.legacyPath+stamp) != legacy ||
		readMigrationTestFile(t, f.legacyPath) != legacy ||
		readMigrationTestFile(t, f.mediaPath) != "audio" {
		t.Fatal("backup or original file contents changed")
	}
	if !strings.Contains(output.String(), "post-apply deemix dry run (--scan-gaps): 1 would download") ||
		!strings.Contains(output.String(), `Would download "Artist - Nouvelle arrivée"`) ||
		strings.Contains(output.String(), `Would download "Artist - Already here"`) {
		t.Fatalf("unexpected post-apply plan: %s", &output)
	}
	if err := migrateSpotDLToDeemix(context.Background(), f.configPath, []string{"example"}, true, &output, f.deps); err == nil {
		t.Fatal("repeated apply should refuse the deemix source")
	}
}

func TestSpotifyMigrationRefusesBeforeWritingIfAnyBackupFails(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	stamp := ".bak.20260102T030405.000000006Z"
	backup := f.legacyPath + stamp
	writeMigrationTestFile(t, backup, "existing backup")
	var output bytes.Buffer
	err := migrateSpotDLToDeemix(context.Background(), f.configPath, []string{"example"}, true, &output, f.deps)
	if err == nil || !strings.Contains(err.Error(), "backup failed") {
		t.Fatalf("want backup refusal, got %v", err)
	}
	if readMigrationTestFile(t, f.configPath+stamp) != f.original ||
		readMigrationTestFile(t, f.configPath) != f.original ||
		readMigrationTestFile(t, backup) != "existing backup" {
		t.Fatal("backup-first ordering or no-clobber failed")
	}
	if _, err := os.Stat(f.newPath); !os.IsNotExist(err) {
		t.Fatalf("seeded state should not exist: %v", err)
	}
}

func TestSpotifyMigrationRefusesISRCOnlyFileWhenCandidateLacksISRC(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	isrcOnly := filepath.Join(filepath.Dir(f.mediaPath), "ISRC only.mp3")
	writeMigrationTestFile(t, isrcOnly, "audio")
	readTags := f.deps.readTags
	f.deps.readTags = func(ctx context.Context, path string) (spotifyMigrationLocal, error) {
		if path == isrcOnly {
			return spotifyMigrationLocal{spotifyMigrationTags: spotifyMigrationTags{ISRC: "USABC2600001"}}, nil
		}
		return readTags(ctx, path)
	}
	f.deps.lookup = func(_ context.Context, id string) spotifyMigrationTags {
		if id != migrationNewTrack {
			t.Fatalf("unexpected metadata lookup for %s", id)
		}
		return spotifyMigrationTags{}
	}
	before := migrationTestSnapshot(t, f.root)
	var output bytes.Buffer
	err := migrateSpotDLToDeemix(context.Background(), f.configPath, []string{"example"}, true, &output, f.deps)
	if err == nil || !strings.Contains(err.Error(), "1 unmatched local files without enough tags") {
		t.Fatalf("expected apply to refuse the ISRC-only file, got %v\n%s", err, &output)
	}
	if after := migrationTestSnapshot(t, f.root); !reflect.DeepEqual(before, after) {
		t.Fatal("refusal changed files")
	}
}

func TestSpotifyMigrationRefusesIneligibleSourcesAndDestinations(t *testing.T) {
	tests := []struct {
		name, want string
		ids        []string
		edit       func(*testing.T, spotifyMigrationFixture)
	}{
		{name: "unknown", want: "unknown source", ids: []string{"missing"}},
		{name: "soundcloud", want: "must have type spotify", ids: []string{"example", "unrelated"}},
		{name: "duplicate source", want: "selected more than once", ids: []string{"example", "example"}},
		{name: "existing seed", want: "requires an unused state path", ids: []string{"example"}, edit: func(t *testing.T, f spotifyMigrationFixture) {
			writeMigrationTestFile(t, f.newPath, "existing state")
		}},
		{name: "track URL", want: "requires a Spotify playlist", ids: []string{"example"}, edit: func(t *testing.T, f spotifyMigrationFixture) {
			writeMigrationTestFile(t, f.configPath, strings.Replace(f.original, "/playlist/", "/track/", 1))
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newSpotifyMigrationFixture(t)
			if test.edit != nil {
				test.edit(t, f)
			}
			f.deps.enumerate = func(context.Context, string) ([]spotifyRemoteTrack, error) {
				t.Fatal("refusal should occur before remote enumeration")
				return nil, nil
			}
			before := migrationTestSnapshot(t, f.root)
			var output bytes.Buffer
			err := migrateSpotDLToDeemix(context.Background(), f.configPath, test.ids, true, &output, f.deps)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q refusal, got %v", test.want, err)
			}
			if after := migrationTestSnapshot(t, f.root); !reflect.DeepEqual(before, after) {
				t.Fatal("refusal changed files")
			}
		})
	}
}

func TestMigrationTitleKeyKeepsVersionAfterFeaturedArtists(t *testing.T) {
	want := migrationTitleKey("Song - Club Mix")
	for _, title := range []string{
		"Song (Club Mix)",
		"Song feat. Guest - Club Mix",
		"Song feat. Guest (Club Mix)",
		"Song ft. Guest [Club Mix]",
		"Song (feat. Guest) [Club Mix]",
		"Song [ft. Guest] (Club Mix)",
	} {
		if got := migrationTitleKey(title); got != want {
			t.Errorf("title key for %q = %q, want %q", title, got, want)
		}
	}
	if migrationTitleKey("Song feat. Guest (Club Mix)") == migrationTitleKey("Song feat. Guest (Radio Edit)") {
		t.Error("club mix and radio edit must have distinct title keys")
	}
	if migrationTitleKey("Song feat. Guest") != migrationTitleKey("Song") {
		t.Error("unadorned featured artist suffix must be removed")
	}
}

func TestRewriteSpotifyMigrationRemovesAdapterMinVersion(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	raw := strings.Replace(f.original, "      extra_args:", "      # spotDL version floor\n      min_version: '4.4.3' # spotDL release\n      extra_args:", 1)
	data, err := rewriteSpotifyMigrationConfig([]byte(raw), map[string]string{"example": "example.sync.spotify"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("min_version:")) || !bytes.Contains(data, []byte("# spotDL version floor")) || !bytes.Contains(data, []byte("# spotDL release")) {
		t.Fatalf("expected min_version removed and its comments preserved:\n%s", data)
	}
	cfg, err := config.ParseSingleFile(f.configPath, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestRewriteSpotifyMigrationRetainsOtherArgsAndOrder(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	raw := strings.Replace(f.original, "        - --print-errors", "        - --print-errors\n        - --bitrate\n        - '320'", 1)
	data, err := rewriteSpotifyMigrationConfig([]byte(raw), map[string]string{"example": "example.sync.spotify"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseSingleFile(f.configPath, data)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Sources[0].Adapter.ExtraArgs; !slices.Equal(got, []string{"--bitrate", "320"}) {
		t.Fatalf("unexpected retained arguments %v", got)
	}
}

func TestSpotifyMigrationInheritsV2Bitrate(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	for _, requested := range []int{128, 320} {
		raw := strings.Replace(f.original, "version: 1\ndefaults:", fmt.Sprintf("version: 2\ndefaults:\n  deemix: {bitrate_kbps: %d}", requested), 1)
		data, err := rewriteSpotifyMigrationConfig([]byte(raw), map[string]string{"example": "example.sync.spotify"})
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.ParseSingleFile(f.configPath, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := config.Validate(cfg); err != nil {
			t.Fatal(err)
		}
		adapter := cfg.Sources[0].Adapter
		if adapter.Kind != "deemix" || adapter.Bitrate(cfg.Defaults) != requested || adapter.BitrateKbps != nil || len(adapter.ExtraArgs) != 0 {
			t.Fatal(string(data))
		}
	}
}

func TestRewriteSpotifyMigrationDropsSpotDLBitrateForDeemix(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	raw := strings.Replace(f.original, "        - --print-errors", "        - --print-errors\n        - --bitrate=320k", 1)
	data, err := rewriteSpotifyMigrationConfig([]byte(raw), map[string]string{"example": "example.sync.spotify"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseSingleFile(f.configPath, data)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(cfg.Sources[0].Adapter.ExtraArgs, "--bitrate=320k") {
		t.Fatalf("spotDL bitrate survived conversion: %v", cfg.Sources[0].Adapter.ExtraArgs)
	}
}

func TestRewriteSpotifyMigrationTreatsNullArgsAsEmpty(t *testing.T) {
	f := newSpotifyMigrationFixture(t)
	raw := strings.Replace(f.original, "      extra_args: # adapter arguments\n        - --headless # used during OAuth\n        - --print-errors\n", "      extra_args: null # adapter arguments\n", 1)
	data, err := rewriteSpotifyMigrationConfig([]byte(raw), map[string]string{"example": "example.sync.spotify"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseSingleFile(f.configPath, data)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Sources[0].Adapter.ExtraArgs, []string{"--bitrate", "320"}) {
		t.Fatalf("expected legacy deemix bitrate, got %v", cfg.Sources[0].Adapter.ExtraArgs)
	}
}
