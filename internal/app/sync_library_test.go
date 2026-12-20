package app

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/output"
)

type libraryTestAdapter struct{}

func (libraryTestAdapter) Kind() string                       { return "test" }
func (libraryTestAdapter) Binary() string                     { return "sh" }
func (libraryTestAdapter) MinVersion() string                 { return "" }
func (libraryTestAdapter) Validate(config.Source) error       { return nil }
func (libraryTestAdapter) RequiredEnv(config.Source) []string { return nil }
func (libraryTestAdapter) BuildExecSpec(source config.Source, _ config.Defaults, timeout time.Duration) (engine.ExecSpec, error) {
	return engine.ExecSpec{Bin: "sh", Dir: source.TargetDir, Timeout: timeout}, nil
}

type libraryTestRunner func(context.Context, engine.ExecSpec) engine.ExecResult

func (r libraryTestRunner) Run(ctx context.Context, spec engine.ExecSpec) engine.ExecResult {
	return r(ctx, spec)
}

func TestSyncNavidromeHook(t *testing.T) {
	for _, test := range []struct {
		name      string
		enabled   bool
		dryRun    bool
		empty     bool
		mixed     bool
		interrupt bool
		scanFails bool
		wantScan  bool
	}{
		{name: "published source", enabled: true, wantScan: true},
		{name: "scan error warns", enabled: true, scanFails: true, wantScan: true},
		{name: "disabled"},
		{name: "dry run", enabled: true, dryRun: true},
		{name: "no source succeeded", enabled: true, empty: true},
		{name: "one source failed", enabled: true, mixed: true},
		{name: "interrupted", enabled: true, interrupt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var scanStarts atomic.Int32
			t.Setenv("UDL_NAVIDROME_PASSWORD", "test-password")
			cfg := config.DefaultConfig()
			cfg.Defaults.StateDir = t.TempDir()
			root := t.TempDir()
			target := filepath.Join(root, "first")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/rest/startScan" {
					scanStarts.Add(1)
					if _, err := os.Stat(filepath.Join(target, "new.mp3")); err != nil {
						t.Errorf("scan ran before source published: %v", err)
					}
					if test.scanFails {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
				}
				fmt.Fprint(w, `{"subsonic-response":{"status":"ok","scanStatus":{"scanning":false}}}`)
			}))
			t.Cleanup(server.Close)
			cfg.LibrarySync = &config.LibrarySyncConfig{Root: root, Navidrome: config.LibraryNavidrome{
				URL: server.URL, Username: "music", ScanLock: filepath.Join(t.TempDir(), "scan.lock"), ScanAfterSync: test.enabled,
			}}
			if !test.empty {
				cfg.Sources = []config.Source{{
					ID: "first", Type: config.SourceTypeSpotify, TargetDir: target, Enabled: true,
					Adapter: config.AdapterSpec{Kind: "test"},
				}}
			}
			if test.mixed {
				cfg.Sources = append(cfg.Sources, config.Source{
					ID: "second", Type: config.SourceTypeSpotify, TargetDir: filepath.Join(root, "second"), Enabled: true,
					Adapter: config.AdapterSpec{Kind: "test"},
				})
			}
			for _, source := range cfg.Sources {
				if err := os.Mkdir(source.TargetDir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			out := new(bytes.Buffer)
			useCase := SyncUseCase{Registry: map[string]engine.Adapter{"test": libraryTestAdapter{}}, Emitter: output.NewJSONEmitter(out),
				Runner: libraryTestRunner(func(_ context.Context, spec engine.ExecSpec) engine.ExecResult {
					if test.interrupt {
						return engine.ExecResult{ExitCode: 130, Interrupted: true}
					}
					if test.mixed && filepath.Base(spec.Dir) == "second" {
						return engine.ExecResult{ExitCode: 1}
					}
					if err := os.WriteFile(filepath.Join(spec.Dir, "new.mp3"), []byte("music"), 0o600); err != nil {
						t.Error(err)
						return engine.ExecResult{ExitCode: 1, Err: err}
					}
					return engine.ExecResult{}
				})}
			result, err := useCase.Run(context.Background(), cfg, SyncRequest{DryRun: test.dryRun}, nil)
			if (err != nil) != test.interrupt || (scanStarts.Load() == 1) != test.wantScan {
				t.Fatalf("sync = %+v, %v, scan starts = %d, events = %s", result, err, scanStarts.Load(), out.String())
			}
			if test.mixed && (result.Succeeded != 1 || result.Failed != 1) {
				t.Fatalf("expected one successful and one failed source: %+v", result)
			}
			if test.scanFails && (result.Succeeded != 1 || result.Failed != 0 ||
				!strings.Contains(out.String(), "\"level\":\"warn\",\"event\":\"library_scan_after_sync\"")) {
				t.Fatalf("scan failure affected sync or did not warn: %+v, events = %s", result, out.String())
			}
		})
	}
}
