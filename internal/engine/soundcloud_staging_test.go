package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
)

func TestSoundCloudSyncStopsOnStagingFailure(t *testing.T) {
	for _, tc := range []struct {
		name, wantError        string
		retained               bool
		reserveDuringPreflight bool
	}{
		{name: "retained stage with no downloads planned", wantError: "staging directory already exists", retained: true},
		{name: "stage reserved during preflight", wantError: "staging directory already exists", reserveDuringPreflight: true},
		{name: "stage under another source target through a symlink", wantError: "inside source \"other\" target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "music")
			otherTarget := filepath.Join(root, "other-music")
			state := filepath.Join(root, "state")
			for _, dir := range []string{target, otherTarget} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.retained && !tc.reserveDuringPreflight {
				stateInsideTarget := filepath.Join(otherTarget, "state")
				if err := os.Mkdir(stateInsideTarget, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(stateInsideTarget, state); err != nil {
					t.Fatal(err)
				}
			}
			source := config.Source{ID: "source", Enabled: true, Type: config.SourceTypeSoundCloud,
				TargetDir: target, URL: "https://soundcloud.com/example/likes", StateFile: "source.scdl",
				Adapter: config.AdapterSpec{Kind: "scdl"}}
			if tc.reserveDuringPreflight {
				if err := os.Mkdir(state, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Config{Defaults: config.Defaults{StateDir: state, ContinueOnError: false}, Sources: []config.Source{
				source, {ID: "other", Enabled: true, TargetDir: otherTarget, Adapter: config.AdapterSpec{Kind: "fake"}},
			}}
			stagePath, err := managedSoundCloudStagePath(state, source.ID)
			if err != nil {
				t.Fatal(err)
			}
			retained := filepath.Join(stagePath, "downloads", "retained.mp3")
			if tc.retained {
				if err := os.MkdirAll(filepath.Dir(retained), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(retained, []byte("retained audio"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("XDG_CONFIG_HOME", root)
			enumerate := enumerateSoundCloudTracksFn
			t.Cleanup(func() { enumerateSoundCloudTracksFn = enumerate })
			lookups := 0
			wantLookups := 0
			if tc.reserveDuringPreflight {
				wantLookups = 1
			}
			enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
				lookups++
				if tc.reserveDuringPreflight {
					if err := os.Mkdir(stagePath, 0o700); err != nil {
						t.Fatal(err)
					}
					return []soundCloudRemoteTrack{{ID: "101"}}, nil
				}
				return nil, nil
			}
			emitter := &captureEventEmitter{}
			runner := &execResultRunner{}
			syncer := NewSyncer(map[string]Adapter{"scdl": fakeAdapter{}, "fake": fakeAdapter{}}, runner, emitter)
			result, err := syncer.Sync(context.Background(), cfg, SyncOptions{
				ConfirmSongChanges: func(string, bool) (bool, error) {
					t.Fatal("offered a removal with unusable staging")
					return false, nil
				},
			})
			if err != nil || result.Total != 2 || result.Attempted != 1 || result.Failed != 1 || result.Succeeded != 0 ||
				lookups != wantLookups || len(runner.specs) != 0 {
				t.Fatalf("expected first source to fail and stop sync, got %+v, %v, %d lookups and %d downloader calls",
					result, err, lookups, len(runner.specs))
			}
			for _, event := range emitter.events {
				if event.Event == output.EventSourceFailed && strings.Contains(event.Message, tc.wantError) &&
					strings.Contains(event.Message, stagePath) {
					if tc.retained {
						if data, err := os.ReadFile(retained); err != nil || string(data) != "retained audio" {
							t.Fatalf("retained download changed: %q, %v", data, err)
						}
					}
					return
				}
			}
			t.Fatalf("missing source failure with stage path: %+v", emitter.events)
		})
	}
}
