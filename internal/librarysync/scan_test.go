package librarysync

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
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
)

const testScanSettle = 45 * time.Millisecond

func scannerFixture(t *testing.T, syncthing, navidrome http.HandlerFunc, options ScanOptions) (config.Config, Scanner) {
	t.Helper()
	cfg, _ := libraryFixture(t)
	nav := httptest.NewServer(navidrome)
	t.Cleanup(nav.Close)
	cfg.LibrarySync.Navidrome = config.LibraryNavidrome{
		URL: nav.URL, Username: "music", ScanLock: filepath.Join(t.TempDir(), "scan.lock"),
		PasswordFile: putFile(t, t.TempDir(), "password", "private-password\n"),
	}
	t.Setenv("UDL_NAVIDROME_PASSWORD", "")
	t.Setenv("UDL_SYNCTHING_API_KEY", "")
	if syncthing != nil {
		server := httptest.NewServer(syncthing)
		t.Cleanup(server.Close)
		cfg.LibrarySync.Syncthing = config.LibrarySyncthing{
			FolderID: "music files", APIURL: server.URL, APIKeyFile: putFile(t, t.TempDir(), "key", "private-key\n"),
		}
	}
	scanner, err := NewScanner(cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	scanner.poll = 10 * time.Millisecond
	scanner.settle = testScanSettle
	return cfg, scanner
}

func writeSyncthing(w http.ResponseWriter, state string, need, inSync, local int, sequence int64) {
	fmt.Fprintf(w, `{"state":%q,"needFiles":%d,"inSyncFiles":%d,"localFiles":%d,"sequence":%d}`, state, need, inSync, local, sequence)
}

func writeNavidrome(w http.ResponseWriter, scanning bool) {
	fmt.Fprintf(w, `{"subsonic-response":{"status":"ok","scanStatus":{"scanning":%t}}}`, scanning)
}

func assertAuth(t *testing.T, r *http.Request) {
	t.Helper()
	query := r.URL.Query()
	salt := query.Get("s")
	sum := md5.Sum([]byte("private-password" + salt))
	if r.Method != "GET" || salt == "" || query.Get("t") != hex.EncodeToString(sum[:]) ||
		query.Get("u") != "music" || query.Get("v") != "1.16.1" || query.Get("c") != "udl" || query.Get("f") != "json" ||
		query.Get("p") != "" {
		t.Error("invalid Subsonic request or authentication")
	}
}

func TestScanSettlesAndSkipsUnchangedSequence(t *testing.T) {
	var syncthingCalls, starts, polls atomic.Int32
	var sequence atomic.Int64
	var lastChange atomic.Value
	sequence.Store(12)
	opts := ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 3 * time.Second}
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/db/status" || r.URL.Query().Get("folder") != "music files" || r.Header.Get("X-API-Key") != "private-key" {
			t.Error("invalid Syncthing request")
		}
		switch syncthingCalls.Add(1) {
		case 1:
			writeSyncthing(w, "syncing", 1, 0, 0, 10)
		case 2:
			writeSyncthing(w, "idle", 1, 0, 0, 10)
		case 3:
			writeSyncthing(w, "idle", 0, 1, 2, 10)
		case 4:
			writeSyncthing(w, "idle", 0, 1, 3, 10)
		case 5:
			writeSyncthing(w, "idle", 0, 2, 3, 10)
		case 6:
			lastChange.Store(time.Now())
			writeSyncthing(w, "idle", 0, 2, 3, sequence.Load())
		default:
			writeSyncthing(w, "idle", 0, 2, 3, sequence.Load())
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		assertAuth(t, r)
		switch r.URL.Path {
		case "/rest/startScan":
			if starts.Add(1) == 1 {
				changed, ok := lastChange.Load().(time.Time)
				if !ok || time.Since(changed) < testScanSettle {
					t.Error("scan started before the last changed sample had settled")
				}
			}
			writeNavidrome(w, true)
		case "/rest/getScanStatus":
			n := polls.Add(1)
			if n == 1 {
				// Changes during scanning must still cause a later scan.
				sequence.Store(13)
			}
			writeNavidrome(w, n == 1)
		default:
			t.Error("unexpected Navidrome request")
			w.WriteHeader(404)
		}
	}, opts)
	first, err := scanner.Run(context.Background(), opts)
	if err != nil || first.Skipped || starts.Load() != 1 || polls.Load() != 2 {
		t.Fatalf("scan = %+v, %v, starts = %d, polls = %d", first, err, starts.Load(), polls.Load())
	}
	if got := readFile(t, cfg.LibrarySync.Navidrome.ScanLock+".sequence"); !strings.HasPrefix(got, "12 ") {
		t.Fatalf("first sequence = %q", got)
	}
	second, err := scanner.Run(context.Background(), ScanOptions{IfChanged: true})
	if err != nil || second.Skipped || starts.Load() != 2 {
		t.Fatalf("changed scan = %+v, %v, starts = %d", second, err, starts.Load())
	}
	third, err := scanner.Run(context.Background(), ScanOptions{IfChanged: true})
	if err != nil || !third.Skipped || starts.Load() != 2 {
		t.Fatalf("unchanged scan = %+v, %v, starts = %d", third, err, starts.Load())
	}
}

func TestScanIfChangedDetectsAppendOnlyTransfers(t *testing.T) {
	var starts atomic.Int32
	opts := ScanOptions{IfChanged: true}
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSyncthing(w, "idle", 0, 1, 1, 12)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}, opts)
	run := func(wantStarts int32, skipped bool) {
		t.Helper()
		result, err := scanner.Run(context.Background(), opts)
		if err != nil || result.Skipped != skipped || starts.Load() != wantStarts {
			t.Fatalf("scan = %+v, %v, starts = %d", result, err, starts.Load())
		}
	}
	run(1, false)
	putFile(t, cfg.LibrarySync.Root, "archive/.udl-stage-write/payload", "staging")
	putFile(t, cfg.LibrarySync.Root, "archive/.udl-temp.mp3", "staging")
	run(1, true)
	putFile(t, cfg.LibrarySync.Root, "archive/new.mp3", "new track")
	run(2, false)
	run(2, true)
}

func TestChangingStagePreventsSettle(t *testing.T) {
	var root atomic.Value
	var calls atomic.Int32
	var started atomic.Bool
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		stage := filepath.Join(root.Load().(string), ".udl-stage-download", "partial")
		if err := os.WriteFile(stage, []byte(fmt.Sprintf("%d", calls.Add(1))), 0o600); err != nil {
			t.Error(err)
		}
		writeSyncthing(w, "idle", 0, 25, 25, 1)
	}, func(w http.ResponseWriter, _ *http.Request) {
		started.Store(true)
		writeNavidrome(w, false)
	}, ScanOptions{WaitSettled: true})
	root.Store(cfg.LibrarySync.Root)
	putFile(t, cfg.LibrarySync.Root, ".udl-stage-download/partial", "new")
	_, err := scanner.Run(context.Background(), ScanOptions{WaitSettled: true, Timeout: 150 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || started.Load() || calls.Load() < 2 {
		t.Fatalf("changing stage allowed scan: calls = %d, started = %v, error = %v", calls.Load(), started.Load(), err)
	}
}

func TestChangingStagePreventsSettleForEveryWriterPrefix(t *testing.T) {
	for _, stageDir := range []string{".udl-stage-source-1", ".udl-append-active", ".udl-promote-1", ".UDL-Stage-Mixed"} {
		t.Run(stageDir, func(t *testing.T) {
			var root atomic.Value
			var calls atomic.Int32
			var started atomic.Bool
			partial := filepath.Join(stageDir, "downloads", "track.part")
			cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				path := filepath.Join(root.Load().(string), partial)
				if err := os.WriteFile(path, []byte(fmt.Sprintf("%d", calls.Add(1))), 0o600); err != nil {
					t.Error(err)
				}
				writeSyncthing(w, "idle", 0, 25, 25, 1)
			}, func(w http.ResponseWriter, _ *http.Request) {
				started.Store(true)
				writeNavidrome(w, false)
			}, ScanOptions{WaitSettled: true})
			root.Store(cfg.LibrarySync.Root)
			putFile(t, cfg.LibrarySync.Root, filepath.ToSlash(partial), "new")
			_, err := scanner.Run(context.Background(), ScanOptions{WaitSettled: true, Timeout: 150 * time.Millisecond})
			if !errors.Is(err, context.DeadlineExceeded) || started.Load() || calls.Load() < 2 {
				t.Fatalf("growing %s allowed scan: calls = %d, started = %v, error = %v", stageDir, calls.Load(), started.Load(), err)
			}
		})
	}
}

func TestScanLockWaitTimesOutBeforeAPICalls(t *testing.T) {
	var calls atomic.Int32
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeNavidrome(w, false)
	}, ScanOptions{})
	held, err := openScanLock(cfg.LibrarySync.Navidrome.ScanLock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	if acquired, err := tryLock(held); err != nil || !acquired {
		t.Fatalf("acquire = %v, %v", acquired, err)
	}
	var message string
	_, err = scanner.Run(context.Background(), ScanOptions{Timeout: 40 * time.Millisecond, OnWait: func(s string) { message = s }})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(message, "Waiting for another process") || calls.Load() != 0 {
		t.Fatalf("contention result: %v, %q, calls = %d", err, message, calls.Load())
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Run(context.Background(), ScanOptions{Timeout: time.Second}); err != nil || calls.Load() != 2 {
		t.Fatalf("scan with released lock: %v, calls = %d", err, calls.Load())
	}
}

func TestScanFailureRedactsSecretsAndDoesNotAdvanceMarker(t *testing.T) {
	var token atomic.Value
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSyncthing(w, "idle", 0, 2, 2, 99)
	}, func(w http.ResponseWriter, r *http.Request) {
		received := r.URL.Query().Get("t")
		token.Store(received)
		fmt.Fprintf(w, `{"subsonic-response":{"status":"failed","error":{"message":%q}}}`, received+" private-password private-key")
	}, ScanOptions{IfChanged: true})
	marker := cfg.LibrarySync.Navidrome.ScanLock + ".sequence"
	if err := os.WriteFile(marker, []byte("12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := scanner.Run(context.Background(), ScanOptions{IfChanged: true, Timeout: time.Second})
	if received, _ := token.Load().(string); err == nil || received == "" || strings.Contains(err.Error(), received) || strings.Contains(err.Error(), "private-") {
		t.Fatalf("expected redacted failure, got %v", err)
	}
	if got := readFile(t, marker); got != "12\n" {
		t.Fatalf("marker advanced after failed scan: %q", got)
	}
}

func TestScanStatusErrorPreservesMarker(t *testing.T) {
	opts := ScanOptions{IfChanged: true}
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSyncthing(w, "idle", 0, 2, 2, 99)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			writeNavidrome(w, true)
			return
		}
		fmt.Fprint(w, `{"subsonic-response":{"status":"ok","scanStatus":{"scanning":false,"error":"scan failed"}}}`)
	}, opts)
	marker := cfg.LibrarySync.Navidrome.ScanLock + ".sequence"
	if err := os.WriteFile(marker, []byte("12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := scanner.Run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "reported a scan error") {
		t.Fatalf("expected Navidrome scan failure, got %v", err)
	}
	if got := readFile(t, marker); got != "12\n" {
		t.Fatalf("marker advanced after failed scan: %q", got)
	}
}

func TestScanIgnoresPreviousErrorWhileRunning(t *testing.T) {
	var polls atomic.Int32
	_, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			writeNavidrome(w, true)
			return
		}
		if polls.Add(1) == 1 {
			fmt.Fprint(w, `{"subsonic-response":{"status":"ok","scanStatus":{"scanning":true,"error":"previous scan failed"}}}`)
			return
		}
		writeNavidrome(w, false)
	}, ScanOptions{})
	_, err := scanner.Run(context.Background(), ScanOptions{Timeout: time.Second})
	if err != nil || polls.Load() != 2 {
		t.Fatalf("scan error = %v, polls = %d, want success after 2 polls", err, polls.Load())
	}
}

func TestScanDoesNotFollowCredentialedRedirects(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	t.Cleanup(target.Close)
	_, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"?"+r.URL.RawQuery, http.StatusFound)
	}, ScanOptions{})
	_, err := scanner.Run(context.Background(), ScanOptions{Timeout: time.Second})
	if err == nil || !strings.Contains(err.Error(), "HTTP 302") || forwarded.Load() != 0 {
		t.Fatalf("redirect result: %v, forwarded = %d", err, forwarded.Load())
	}
}

func TestReadSecretRefusesInsecurePermissions(t *testing.T) {
	t.Setenv("UDL_NAVIDROME_PASSWORD", "")
	file := putFile(t, t.TempDir(), "password", "secret")
	if err := os.Chmod(file, 0o640); err != nil {
		t.Fatal(err)
	}
	if secret, err := readSecret(file, "UDL_NAVIDROME_PASSWORD"); err == nil || secret != "" || !strings.Contains(err.Error(), "group or world") {
		t.Fatalf("insecure file result: %q, %v", secret, err)
	}
	t.Setenv("UDL_NAVIDROME_PASSWORD", "env secret")
	if secret, err := readSecret("", "UDL_NAVIDROME_PASSWORD"); err != nil || secret != "env secret" {
		t.Fatalf("environment secret result: %q, %v", secret, err)
	}
}
