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
	"runtime"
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

func writeSyncthing(w http.ResponseWriter, state string, need int) {
	fmt.Fprintf(w, `{"state":%q,"needFiles":%d}`, state, need)
}

func writeNavidrome(w http.ResponseWriter, scanning bool) {
	fmt.Fprintf(w, `{"subsonic-response":{"status":"ok","scanStatus":{"scanning":%t}}}`, scanning)
}

func writeNavidromeWithLastScan(w http.ResponseWriter, scanning bool, lastScan string) {
	fmt.Fprintf(w, `{"subsonic-response":{"status":"ok","scanStatus":{"scanning":%t,"lastScan":%q}}}`, scanning, lastScan)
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

func TestScanUnchangedSkipsWithoutLockOrSettle(t *testing.T) {
	var navCalls, syncCalls atomic.Int32
	opts := ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 3 * time.Second}
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, r *http.Request) {
		syncCalls.Add(1)
		if r.URL.Path != "/rest/db/status" || r.URL.Query().Get("folder") != "music files" || r.Header.Get("X-API-Key") != "private-key" {
			t.Error("invalid Syncthing request")
		}
		// The peer goes offline after the first scan.
		writeSyncthing(w, "idle", int(syncCalls.Load()-1))
	}, func(w http.ResponseWriter, r *http.Request) {
		assertAuth(t, r)
		navCalls.Add(1)
		writeNavidrome(w, false)
	}, opts)
	putFile(t, cfg.LibrarySync.Root, "archive/one.mp3", "one")

	first, err := scanner.Run(context.Background(), opts)
	if err != nil || first.Skipped || first.Warning != "" || navCalls.Load() != 3 || syncCalls.Load() != 1 {
		t.Fatalf("first scan = %+v, %v, nav = %d, sync = %d", first, err, navCalls.Load(), syncCalls.Load())
	}

	// Hold the lock and set a long settle window to prove an unchanged run skips before either.
	held, err := openScanLock(cfg.LibrarySync.Navidrome.ScanLock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	if acquired, err := tryLock(held); err != nil || !acquired {
		t.Fatalf("acquire = %v, %v", acquired, err)
	}
	scanner.settle = 2 * time.Second
	start := time.Now()
	second, err := scanner.Run(context.Background(), ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 500 * time.Millisecond})
	elapsed := time.Since(start)
	if err != nil || !second.Skipped || second.Warning == "" || elapsed >= 400*time.Millisecond || navCalls.Load() != 3 {
		t.Fatalf("unchanged scan = %+v, %v, elapsed = %v, nav = %d, sync = %d", second, err, elapsed, navCalls.Load(), syncCalls.Load())
	}
}

func TestScanOldFormatMarkerDoesNotMatch(t *testing.T) {
	var starts atomic.Int32
	opts := ScanOptions{IfChanged: true, Timeout: time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}, opts)
	putFile(t, cfg.LibrarySync.Root, "archive/one.mp3", "one")
	marker := cfg.LibrarySync.Navidrome.ScanLock + ".sequence"
	if err := os.WriteFile(marker, []byte("12 1 3 2026-01-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Run(context.Background(), opts)
	if err != nil || result.Skipped || starts.Load() != 1 {
		t.Fatalf("scan with old marker = %+v, %v, starts = %d", result, err, starts.Load())
	}
	got := strings.TrimSpace(readFile(t, marker))
	if !validSHA256Hex(got) {
		t.Fatalf("marker not updated to sha256 fingerprint: %q", got)
	}
}

func TestScanSyncthingStatesWarnAndStillScan(t *testing.T) {
	for _, tc := range []struct {
		name        string
		unreachable bool
		handler     http.HandlerFunc
	}{
		{
			name: "pending files",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeSyncthing(w, "idle", 2)
			},
		},
		{
			name: "error state",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"state":"error","error":"private-key leaked","needFiles":0}`)
			},
		},
		{
			name: "paused state",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeSyncthing(w, "paused", 0)
			},
		},
		{
			name: "paused bool",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"paused":true}`)
			},
		},
		{
			name: "paused http 404",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "folder paused private-key", http.StatusNotFound)
			},
		},
		{
			name:        "unreachable",
			unreachable: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeSyncthing(w, "idle", 0)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var syncCalls, starts atomic.Int32
			opts := ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 2 * time.Second}
			cfg, _ := libraryFixture(t)
			nav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assertAuth(t, r)
				if r.URL.Path == "/rest/startScan" {
					starts.Add(1)
				}
				writeNavidrome(w, false)
			}))
			t.Cleanup(nav.Close)
			syncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				syncCalls.Add(1)
				tc.handler(w, r)
			}))
			if tc.unreachable {
				syncSrv.Close()
			} else {
				t.Cleanup(syncSrv.Close)
			}
			cfg.LibrarySync.Navidrome = config.LibraryNavidrome{
				URL: nav.URL, Username: "music", ScanLock: filepath.Join(t.TempDir(), "scan.lock"),
				PasswordFile: putFile(t, t.TempDir(), "password", "private-password\n"),
			}
			cfg.LibrarySync.Syncthing = config.LibrarySyncthing{
				FolderID: "music files", APIURL: syncSrv.URL, APIKeyFile: putFile(t, t.TempDir(), "key", "private-key\n"),
			}
			t.Setenv("UDL_NAVIDROME_PASSWORD", "")
			t.Setenv("UDL_SYNCTHING_API_KEY", "")
			scanner, err := NewScanner(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			scanner.poll = 10 * time.Millisecond
			scanner.settle = testScanSettle

			putFile(t, cfg.LibrarySync.Root, "archive/complete.mp3", "complete track")
			result, err := scanner.Run(context.Background(), opts)
			if err != nil || result.Skipped || starts.Load() != 1 {
				t.Fatalf("scan = %+v, %v, starts = %d", result, err, starts.Load())
			}
			if result.Warning == "" {
				t.Fatalf("expected Syncthing warning, got empty warning")
			}
			if strings.Contains(result.Warning, "private-key") {
				t.Fatalf("Syncthing warning leaked API key: %q", result.Warning)
			}
			if !tc.unreachable && syncCalls.Load() != 1 {
				t.Fatalf("expected 1 Syncthing read, got %d", syncCalls.Load())
			}
		})
	}
}

func TestScanWithoutSourcesDetectsArrivals(t *testing.T) {
	var starts atomic.Int32
	opts := ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 2 * time.Second}
	cfg, _ := libraryFixture(t)
	cfg.Sources = nil
	nav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertAuth(t, r)
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}))
	t.Cleanup(nav.Close)
	cfg.LibrarySync.Navidrome = config.LibraryNavidrome{
		URL: nav.URL, Username: "music", ScanLock: filepath.Join(t.TempDir(), "scan.lock"),
		PasswordFile: putFile(t, t.TempDir(), "password", "private-password\n"),
	}
	t.Setenv("UDL_NAVIDROME_PASSWORD", "")
	scanner, err := NewScanner(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	scanner.poll = 10 * time.Millisecond
	scanner.settle = testScanSettle

	putFile(t, cfg.LibrarySync.Root, "archive/one.mp3", "one")
	first, err := scanner.Run(context.Background(), opts)
	if err != nil || first.Skipped || first.Warning != "" || starts.Load() != 1 {
		t.Fatalf("first scan = %+v, %v, starts = %d", first, err, starts.Load())
	}

	putFile(t, cfg.LibrarySync.Root, "archive/two.mp3", "two")
	second, err := scanner.Run(context.Background(), opts)
	if err != nil || second.Skipped || starts.Load() != 2 {
		t.Fatalf("arrival scan = %+v, %v, starts = %d", second, err, starts.Load())
	}
}

func TestChangingStagingDoesNotDelayOrTriggerScan(t *testing.T) {
	var starts atomic.Int32
	opts := ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 2 * time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}, opts)
	putFile(t, cfg.LibrarySync.Root, "archive/one.mp3", "one")

	stageDirs := []string{".udl-stage-source-1", ".udl-append-active", ".udl-promote-1", ".UDL-Stage-Mixed", ".stversions"}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			for _, dir := range stageDirs {
				p := filepath.Join(cfg.LibrarySync.Root, dir, "part.bin")
				_ = os.MkdirAll(filepath.Dir(p), 0o700)
				_ = os.WriteFile(p, []byte(fmt.Sprintf("%d", i)), 0o600)
			}
			_ = os.WriteFile(filepath.Join(cfg.LibrarySync.Root, "archive", "downloading.mp3.part"), []byte(fmt.Sprintf("%d", i)), 0o600)
			_ = os.WriteFile(filepath.Join(cfg.LibrarySync.Root, "archive", ".udl-temp.mp3"), []byte(fmt.Sprintf("%d", i)), 0o600)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		<-done
	})

	first, err := scanner.Run(context.Background(), opts)
	if err != nil || first.Skipped || starts.Load() != 1 {
		t.Fatalf("scan during staging activity = %+v, %v, starts = %d", first, err, starts.Load())
	}
	second, err := scanner.Run(context.Background(), opts)
	if err != nil || !second.Skipped || starts.Load() != 1 {
		t.Fatalf("staging-only change should skip: %+v, %v, starts = %d", second, err, starts.Load())
	}
	close(stop)
	<-done
}

func TestGrowingVisibleFileWaitsUntilQuietAndPreservesMarkerOnTimeout(t *testing.T) {
	var starts atomic.Int32
	opts := ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 2 * time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}, opts)
	putFile(t, cfg.LibrarySync.Root, "archive/one.mp3", "one")
	if _, err := scanner.Run(context.Background(), opts); err != nil || starts.Load() != 1 {
		t.Fatalf("initial scan: %v, starts = %d", err, starts.Load())
	}
	marker := cfg.LibrarySync.Navidrome.ScanLock + ".sequence"
	beforeMarker := readFile(t, marker)

	growing := putFile(t, cfg.LibrarySync.Root, "sets/copying.mp3", "x")
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			f, err := os.OpenFile(growing, os.O_WRONLY|os.O_APPEND, 0o600)
			if err == nil {
				_, _ = f.WriteString("x")
				_ = f.Close()
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()

	_, err := scanner.Run(context.Background(), ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 180 * time.Millisecond})
	close(stop)
	<-done
	if !errors.Is(err, context.DeadlineExceeded) || starts.Load() != 1 {
		t.Fatalf("growing visible file allowed scan: err = %v, starts = %d", err, starts.Load())
	}
	if got := readFile(t, marker); got != beforeMarker {
		t.Fatalf("marker changed on settle timeout: got %q, want %q", got, beforeMarker)
	}

	after, err := scanner.Run(context.Background(), opts)
	if err != nil || after.Skipped || starts.Load() != 2 {
		t.Fatalf("scan after growth stopped = %+v, %v, starts = %d", after, err, starts.Load())
	}
	if got := readFile(t, marker); got == beforeMarker {
		t.Fatalf("marker did not advance after completed scan")
	}
}

func TestChangeWhileWaitingForLockSettlesAgain(t *testing.T) {
	var starts atomic.Int32
	var changeTime atomic.Value
	opts := ScanOptions{WaitSettled: true, IfChanged: true, Timeout: 3 * time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
			changed, ok := changeTime.Load().(time.Time)
			if !ok || time.Since(changed) < testScanSettle {
				t.Errorf("scan started before change made while waiting for lock settled (elapsed=%v)", time.Since(changed))
			}
		}
		writeNavidrome(w, false)
	}, opts)
	putFile(t, cfg.LibrarySync.Root, "archive/a.mp3", "a")

	held, err := openScanLock(cfg.LibrarySync.Navidrome.ScanLock)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if acquired, err := tryLock(held); err != nil || !acquired {
		t.Fatalf("acquire = %v, %v", acquired, err)
	}

	waiting := make(chan struct{}, 1)
	runOpts := opts
	runOpts.OnWait = func(string) {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	errCh := make(chan error, 1)
	go func() {
		res, err := scanner.Run(context.Background(), runOpts)
		if err == nil && res.Skipped {
			err = errors.New("unexpected skip")
		}
		errCh <- err
	}()

	select {
	case <-waiting:
	case <-time.After(2 * time.Second):
		t.Fatal("scanner did not wait for lock after initial settle")
	}
	putFile(t, cfg.LibrarySync.Root, "archive/b.mp3", "b")
	changeTime.Store(time.Now())
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	if err := <-errCh; err != nil || starts.Load() != 1 {
		t.Fatalf("scan after lock release = %v, starts = %d", err, starts.Load())
	}
	next, err := scanner.Run(context.Background(), ScanOptions{IfChanged: true, Timeout: time.Second})
	if err != nil || !next.Skipped || starts.Load() != 1 {
		t.Fatalf("subsequent scan should skip after post-lock settle: %+v, %v, starts = %d", next, err, starts.Load())
	}
}

func TestScanSkipsWhenMarkerMatchesAfterLockWait(t *testing.T) {
	var starts atomic.Int32
	opts := ScanOptions{IfChanged: true, Timeout: 2 * time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}, opts)
	putFile(t, cfg.LibrarySync.Root, "archive/a.mp3", "a")
	stamp, err := scanner.fingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	held, err := openScanLock(cfg.LibrarySync.Navidrome.ScanLock)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if acquired, err := tryLock(held); err != nil || !acquired {
		t.Fatalf("acquire = %v, %v", acquired, err)
	}

	waiting := make(chan struct{}, 1)
	runOpts := opts
	runOpts.OnWait = func(string) {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	type outcome struct {
		res ScanResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := scanner.Run(context.Background(), runOpts)
		done <- outcome{res, err}
	}()

	select {
	case <-waiting:
	case <-time.After(2 * time.Second):
		t.Fatal("scanner did not wait for lock")
	}
	if err := recordScanStamp(cfg.LibrarySync.Navidrome.ScanLock+".sequence", stamp); err != nil {
		t.Fatal(err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	got := <-done
	if got.err != nil || !got.res.Skipped || starts.Load() != 0 {
		t.Fatalf("expected under-lock skip, got %+v, %v, starts = %d", got.res, got.err, starts.Load())
	}
}

func TestChangeDuringScanRemainsEligibleForNextRun(t *testing.T) {
	var starts, statusAfterStart atomic.Int32
	var root string
	opts := ScanOptions{IfChanged: true, Timeout: 2 * time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		assertAuth(t, r)
		switch r.URL.Path {
		case "/rest/startScan":
			starts.Add(1)
			writeNavidrome(w, true)
		case "/rest/getScanStatus":
			if starts.Load() == 1 && statusAfterStart.Add(1) == 1 {
				putFile(t, root, "archive/during.mp3", "arrived mid-scan")
				writeNavidrome(w, true)
				return
			}
			writeNavidrome(w, false)
		default:
			t.Errorf("unexpected Navidrome request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, opts)
	root = cfg.LibrarySync.Root
	putFile(t, root, "archive/initial.mp3", "initial")

	first, err := scanner.Run(context.Background(), opts)
	if err != nil || first.Skipped || starts.Load() != 1 {
		t.Fatalf("first scan = %+v, %v, starts = %d", first, err, starts.Load())
	}
	second, err := scanner.Run(context.Background(), opts)
	if err != nil || second.Skipped || starts.Load() != 2 {
		t.Fatalf("change during scan was missed: %+v, %v, starts = %d", second, err, starts.Load())
	}
	third, err := scanner.Run(context.Background(), opts)
	if err != nil || !third.Skipped || starts.Load() != 2 {
		t.Fatalf("unchanged third scan = %+v, %v, starts = %d", third, err, starts.Load())
	}
}

func TestSameSizeSameMtimeAtomicReplacementTriggersScan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("inode tracking is unix-only")
	}
	var starts atomic.Int32
	opts := ScanOptions{IfChanged: true, Timeout: time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}, opts)
	track := putFile(t, cfg.LibrarySync.Root, "sets/track.mp3", "AAAA")
	fixedTime := time.Date(2025, 6, 1, 12, 0, 0, 123456789, time.UTC)
	if err := os.Chtimes(track, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(track)
	if err != nil {
		t.Fatal(err)
	}

	first, err := scanner.Run(context.Background(), opts)
	if err != nil || first.Skipped || starts.Load() != 1 {
		t.Fatalf("first scan = %+v, %v, starts = %d", first, err, starts.Load())
	}

	tmp := filepath.Join(filepath.Dir(track), ".udl-replace.tmp")
	if err := os.WriteFile(tmp, []byte("BBBB"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, track); err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(track)
	if err != nil {
		t.Fatal(err)
	}
	if beforeInfo.Size() != afterInfo.Size() || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) || fileInode(beforeInfo) == fileInode(afterInfo) {
		t.Fatalf("replacement did not preserve size+mtime with new inode: before=%v/%d after=%v/%d",
			beforeInfo.ModTime(), fileInode(beforeInfo), afterInfo.ModTime(), fileInode(afterInfo))
	}

	second, err := scanner.Run(context.Background(), opts)
	if err != nil || second.Skipped || starts.Load() != 2 {
		t.Fatalf("atomic replacement did not trigger scan: %+v, %v, starts = %d", second, err, starts.Load())
	}
}

func TestNavidromeWaitsForRunningScanBeforeStartScan(t *testing.T) {
	var preStatusCalls, starts, postStatusCalls atomic.Int32
	const t0 = "2026-12-29T10:00:00Z"
	const t1 = "2026-12-29T10:00:05Z"
	opts := ScanOptions{IfChanged: true, Timeout: 2 * time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		assertAuth(t, r)
		switch r.URL.Path {
		case "/rest/getScanStatus":
			if starts.Load() == 0 {
				if preStatusCalls.Add(1) <= 2 {
					fmt.Fprintf(w, `{"subsonic-response":{"status":"ok","scanStatus":{"scanning":true,"lastScan":%q,"error":"prior error"}}}`, t0)
					return
				}
				writeNavidromeWithLastScan(w, false, t0)
				return
			}
			postStatusCalls.Add(1)
			writeNavidromeWithLastScan(w, false, t1)
		case "/rest/startScan":
			if preStatusCalls.Load() < 3 {
				t.Errorf("startScan called before active scan became idle (preStatusCalls=%d)", preStatusCalls.Load())
			}
			starts.Add(1)
			writeNavidromeWithLastScan(w, false, t1)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, opts)
	putFile(t, cfg.LibrarySync.Root, "archive/one.mp3", "one")

	result, err := scanner.Run(context.Background(), opts)
	if err != nil || result.Skipped || preStatusCalls.Load() != 3 || starts.Load() != 1 || postStatusCalls.Load() != 1 {
		t.Fatalf("result = %+v, %v, pre=%d, starts=%d, post=%d", result, err, preStatusCalls.Load(), starts.Load(), postStatusCalls.Load())
	}
}

func TestNavidromeStaleIdleWithoutLastScanProgressFailsAndPreservesMarker(t *testing.T) {
	const t0 = "2026-12-29T10:00:00Z"
	for _, tc := range []struct {
		name      string
		after     string
		wantErr   error
		wantPolls int32
	}{
		{name: "same timestamp", after: t0, wantErr: context.DeadlineExceeded, wantPolls: 2},
		{name: "earlier timestamp", after: "2026-12-29T09:55:00Z", wantErr: context.DeadlineExceeded, wantPolls: 2},
		{name: "same instant different offset", after: "2026-12-29T11:00:00+01:00", wantErr: context.DeadlineExceeded, wantPolls: 2},
		{name: "omitted after present", after: "", wantErr: context.DeadlineExceeded, wantPolls: 2},
		{name: "invalid timestamp", after: "not-a-timestamp", wantPolls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var starts, postPolls atomic.Int32
			opts := ScanOptions{IfChanged: true, Timeout: 120 * time.Millisecond}
			cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
				assertAuth(t, r)
				switch r.URL.Path {
				case "/rest/startScan":
					starts.Add(1)
					writeNavidromeWithLastScan(w, false, tc.after)
				case "/rest/getScanStatus":
					if starts.Load() == 0 {
						writeNavidromeWithLastScan(w, false, t0)
						return
					}
					postPolls.Add(1)
					if tc.after == "" {
						writeNavidrome(w, false)
						return
					}
					writeNavidromeWithLastScan(w, false, tc.after)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}, opts)
			marker := cfg.LibrarySync.Navidrome.ScanLock + ".sequence"
			if err := os.WriteFile(marker, []byte("previous-marker\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := scanner.Run(context.Background(), opts)
			if err == nil || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) || starts.Load() != 1 || postPolls.Load() < tc.wantPolls {
				t.Fatalf("stale idle reply should fail: err=%v, starts=%d, postPolls=%d", err, starts.Load(), postPolls.Load())
			}
			if got := readFile(t, marker); got != "previous-marker\n" {
				t.Fatalf("marker advanced despite stale idle replies: %q", got)
			}
		})
	}
}

func TestNavidromeFastScanWithAdvancedLastScanAdvancesMarker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before string
		after  string
	}{
		{name: "normal timestamp advance", before: "2026-12-29T10:00:00Z", after: "2026-12-29T10:00:01Z"},
		{name: "sub-second timestamp advance", before: "2026-12-29T10:00:00.100Z", after: "2026-12-29T10:00:00.200Z"},
		{name: "offset timestamp advance", before: "2026-12-29T10:00:00Z", after: "2026-12-29T11:00:01+01:00"},
		{name: "first scan from zero time", before: "0001-01-01T00:00:00Z", after: "2026-12-29T10:00:01Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var starts atomic.Int32
			opts := ScanOptions{IfChanged: true, Timeout: time.Second}
			cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
				assertAuth(t, r)
				if r.URL.Path == "/rest/startScan" {
					starts.Add(1)
					writeNavidromeWithLastScan(w, false, tc.after)
					return
				}
				if starts.Load() == 0 {
					writeNavidromeWithLastScan(w, false, tc.before)
					return
				}
				writeNavidromeWithLastScan(w, false, tc.after)
			}, opts)
			putFile(t, cfg.LibrarySync.Root, "archive/fast.mp3", "fast")

			result, err := scanner.Run(context.Background(), opts)
			if err != nil || result.Skipped || starts.Load() != 1 {
				t.Fatalf("fast scan = %+v, %v, starts = %d", result, err, starts.Load())
			}
			marker := cfg.LibrarySync.Navidrome.ScanLock + ".sequence"
			if got := strings.TrimSpace(readFile(t, marker)); !validSHA256Hex(got) {
				t.Fatalf("marker did not advance: %q", got)
			}
		})
	}
}

func TestNavidromeMissingLastScanKeepsTodaysBehaviour(t *testing.T) {
	var starts atomic.Int32
	opts := ScanOptions{IfChanged: true, Timeout: time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		assertAuth(t, r)
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}, opts)
	putFile(t, cfg.LibrarySync.Root, "archive/one.mp3", "one")

	result, err := scanner.Run(context.Background(), opts)
	if err != nil || result.Skipped || starts.Load() != 1 {
		t.Fatalf("missing lastScan scan = %+v, %v, starts = %d", result, err, starts.Load())
	}
	marker := cfg.LibrarySync.Navidrome.ScanLock + ".sequence"
	if got := strings.TrimSpace(readFile(t, marker)); !validSHA256Hex(got) {
		t.Fatalf("marker did not advance: %q", got)
	}
}

func TestScanWithoutIfChangedNeverTouchesMarker(t *testing.T) {
	var starts atomic.Int32
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSyncthing(w, "idle", 0)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
		}
		writeNavidrome(w, false)
	}, ScanOptions{})
	putFile(t, cfg.LibrarySync.Root, "archive/one.mp3", "one")
	marker := cfg.LibrarySync.Navidrome.ScanLock + ".sequence"

	if res, err := scanner.Run(context.Background(), ScanOptions{Timeout: time.Second}); err != nil || res.Skipped || starts.Load() != 1 {
		t.Fatalf("plain scan = %+v, %v, starts = %d", res, err, starts.Load())
	}
	assertMissing(t, marker)

	if res, err := scanner.Run(context.Background(), ScanOptions{WaitSettled: true, Timeout: time.Second}); err != nil || res.Skipped || starts.Load() != 2 {
		t.Fatalf("wait-settled scan = %+v, %v, starts = %d", res, err, starts.Load())
	}
	assertMissing(t, marker)

	if err := os.WriteFile(marker, []byte("existing-marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := scanner.Run(context.Background(), ScanOptions{Timeout: time.Second}); err != nil || res.Skipped || starts.Load() != 3 {
		t.Fatalf("plain scan with existing marker = %+v, %v, starts = %d", res, err, starts.Load())
	}
	if got := readFile(t, marker); got != "existing-marker\n" {
		t.Fatalf("plain scan modified existing marker: %q", got)
	}
}

func TestScanPermissionErrorFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission check requires non-root unix")
	}
	opts := ScanOptions{IfChanged: true, Timeout: time.Second}
	cfg, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Navidrome should not be called on permission error")
		writeNavidrome(w, false)
	}, opts)
	blocked := filepath.Join(cfg.LibrarySync.Root, "private")
	if err := os.MkdirAll(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	putFile(t, blocked, "song.mp3", "x")
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o700) })

	_, err := scanner.Run(context.Background(), opts)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected permission error, got %v", err)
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
	if _, err := scanner.Run(context.Background(), ScanOptions{Timeout: time.Second}); err != nil || calls.Load() != 3 {
		t.Fatalf("scan with released lock: %v, calls = %d", err, calls.Load())
	}
}

func TestScanFailureRedactsSecretsAndDoesNotAdvanceMarker(t *testing.T) {
	var token atomic.Value
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSyncthing(w, "idle", 0)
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
	var starts atomic.Int32
	opts := ScanOptions{IfChanged: true, Timeout: time.Second}
	cfg, scanner := scannerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		writeSyncthing(w, "idle", 0)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
			writeNavidrome(w, true)
			return
		}
		if starts.Load() == 0 {
			writeNavidrome(w, false)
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
	var starts, polls atomic.Int32
	_, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			starts.Add(1)
			writeNavidrome(w, true)
			return
		}
		if starts.Load() == 0 {
			writeNavidrome(w, false)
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
