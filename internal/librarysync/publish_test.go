//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package librarysync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const testPublishSource = "spotify-deemix"

func publishRoots(t *testing.T) (string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, l := filepath.Join(base, "scratch"), filepath.Join(base, "library")
	if err := errors.Join(os.MkdirAll(s, 0o755), os.MkdirAll(l, 0o755)); err != nil {
		t.Fatal(err)
	}
	return s, l
}

func writeFixture(t *testing.T, root, rel string, data []byte) (string, string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return full, hex.EncodeToString(sum[:])
}

func assertNoTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), publishTempPrefix) {
			t.Fatalf("leftover temp %q in %q", e.Name(), dir)
		}
	}
}

func wantFail(t *testing.T, label string, added bool, err error) {
	t.Helper()
	if err == nil || added {
		t.Fatalf("%s: want error and added=false, got added=%v err=%v", label, added, err)
	}
}

type cancelOnErr struct {
	context.Context
	cancel       context.CancelFunc
	calls, limit int
}

func (c *cancelOnErr) Err() error {
	if c.calls++; c.calls >= c.limit {
		c.cancel()
	}
	return c.Context.Err()
}

func TestPublishTrackNewRepeatAndOrphan(t *testing.T) {
	s, l := publishRoots(t)
	mp3, flac := []byte("ID3-mp3"), bytes.Repeat([]byte("fLaC-"), 4096)
	srcMP3, sumMP3 := writeFixture(t, s, "One.mp3", mp3)
	_, sumFLAC := writeFixture(t, s, "Artist/Album/02.flac", flac)

	if added, err := PublishTrack(context.Background(), s, l, testPublishSource, "One.mp3", sumMP3); err != nil || !added {
		t.Fatalf("new mp3: added=%v err=%v", added, err)
	}
	destMP3 := filepath.Join(l, testPublishSource, "One.mp3")
	srcInfo, _ := os.Lstat(srcMP3)
	before, _ := os.Lstat(destMP3)
	if got, err := os.ReadFile(destMP3); err != nil || !bytes.Equal(got, mp3) || os.SameFile(srcInfo, before) {
		t.Fatalf("mp3 copy invalid: err=%v same=%v", err, os.SameFile(srcInfo, before))
	}
	if added, err := PublishTrack(context.Background(), s, l, testPublishSource, "Artist/Album/02.flac", sumFLAC); err != nil || !added {
		t.Fatalf("nested flac: added=%v err=%v", added, err)
	}
	destFLAC := filepath.Join(l, testPublishSource, "Artist", "Album", "02.flac")
	if got, err := os.ReadFile(destFLAC); err != nil || !bytes.Equal(got, flac) {
		t.Fatalf("flac mismatch: err=%v", err)
	}
	assertNoTemps(t, filepath.Dir(destFLAC))

	// A retry preserves the inode and mtime even with a leftover temporary file.
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	_ = os.Chtimes(destMP3, past, past)
	before, _ = os.Lstat(destMP3)
	if added, err := PublishTrack(context.Background(), s, l, testPublishSource, "One.mp3", sumMP3); err != nil || added {
		t.Fatalf("repeat: added=%v err=%v", added, err)
	}
	if after, _ := os.Lstat(destMP3); !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("repeat modified destination")
	}
	orphan := filepath.Join(l, testPublishSource, publishTempPrefix+"orphan"+publishTempSuffix)
	_ = os.WriteFile(orphan, []byte("partial"), 0o600)
	_, sumR := writeFixture(t, s, "retry.mp3", []byte("retry"))
	if added, err := PublishTrack(context.Background(), s, l, testPublishSource, "retry.mp3", sumR); err != nil || !added {
		t.Fatalf("orphan retry: added=%v err=%v", added, err)
	}
	if _, err := os.Lstat(orphan); err != nil {
		t.Fatalf("orphan removed: %v", err)
	}
}

func TestPublishTrackConflictsAndRaces(t *testing.T) {
	s, l := publishRoots(t)
	_, sum := writeFixture(t, s, "t.mp3", []byte("new"))
	dest, _ := writeFixture(t, l, testPublishSource+"/t.mp3", []byte("old"))
	before, _ := os.Lstat(dest)
	a, e := PublishTrack(context.Background(), s, l, testPublishSource, "t.mp3", sum)
	wantFail(t, "conflict", a, e)
	if got, _ := os.ReadFile(dest); string(got) != "old" {
		t.Fatal("destination overwritten")
	}
	if after, _ := os.Lstat(dest); !os.SameFile(before, after) {
		t.Fatal("destination inode changed")
	}

	writeFixture(t, l, testPublishSource+"/empty.mp3", nil)
	_ = os.MkdirAll(filepath.Join(l, testPublishSource, "dir.mp3"), 0o755)
	writeFixture(t, l, testPublishSource+"/Album", []byte("file"))
	for _, rel := range []string{"empty.mp3", "dir.mp3", "Album/song.mp3"} {
		_, h := writeFixture(t, s, rel, []byte("audio"))
		a, e := PublishTrack(context.Background(), s, l, testPublishSource, rel, h)
		wantFail(t, rel, a, e)
	}

	// Concurrent identical and conflicting races under -race.
	_, sameSum := writeFixture(t, s, "same.mp3", bytes.Repeat([]byte("same-"), 2048))
	var addedCount int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if added, err := PublishTrack(context.Background(), s, l, testPublishSource, "same.mp3", sameSum); err != nil {
				t.Errorf("identical race: %v", err)
			} else if added {
				mu.Lock()
				addedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if addedCount != 1 {
		t.Fatalf("identical race added=%d, want 1", addedCount)
	}

	s2, _ := publishRoots(t)
	dA, dB := bytes.Repeat([]byte("A-"), 4096), bytes.Repeat([]byte("B-"), 4096)
	_, hA := writeFixture(t, s, "race.mp3", dA)
	_, hB := writeFixture(t, s2, "race.mp3", dB)
	var r [2]struct {
		added bool
		err   error
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		r[0].added, r[0].err = PublishTrack(context.Background(), s, l, testPublishSource, "race.mp3", hA)
	}()
	go func() {
		defer wg.Done()
		r[1].added, r[1].err = PublishTrack(context.Background(), s2, l, testPublishSource, "race.mp3", hB)
	}()
	wg.Wait()
	if (r[0].err == nil) == (r[1].err == nil) || r[0].added == r[1].added {
		t.Fatalf("conflicting race: %+v", r)
	}
	if got, err := os.ReadFile(filepath.Join(l, testPublishSource, "race.mp3")); err != nil || (!bytes.Equal(got, dA) && !bytes.Equal(got, dB)) {
		t.Fatalf("race corrupted winner: err=%v", err)
	}
	assertNoTemps(t, filepath.Join(l, testPublishSource))
}

func TestPublishTrackSymlinksAndAliases(t *testing.T) {
	s, l := publishRoots(t)
	data := []byte("audio")
	base := filepath.Dir(s)
	outDir := filepath.Join(base, "out")
	outFile, outSum := writeFixture(t, outDir, "real.mp3", data)
	_, sum := writeFixture(t, s, "Artist/t.mp3", data)

	sLink, lLink := filepath.Join(base, "sL"), filepath.Join(base, "lL")
	_ = os.Symlink(s, sLink)
	_ = os.Symlink(l, lLink)
	for _, roots := range [][2]string{{sLink, l}, {s, lLink}} {
		a, e := PublishTrack(context.Background(), roots[0], roots[1], testPublishSource, "Artist/t.mp3", sum)
		wantFail(t, "symlink root", a, e)
	}
	_ = os.Symlink(outFile, filepath.Join(s, "f.mp3"))
	_ = os.Symlink(filepath.Join(outDir, "missing.mp3"), filepath.Join(s, "d.mp3"))
	_ = os.Symlink(outDir, filepath.Join(s, "dir"))
	for _, rel := range []string{"f.mp3", "d.mp3", "dir/real.mp3"} {
		a, e := PublishTrack(context.Background(), s, l, testPublishSource, rel, outSum)
		wantFail(t, "scratch symlink "+rel, a, e)
	}

	outLib := filepath.Join(base, "out-lib")
	_ = os.MkdirAll(outLib, 0o755)
	srcDir := filepath.Join(l, testPublishSource)
	_ = os.Symlink(outLib, srcDir)
	a, e := PublishTrack(context.Background(), s, l, testPublishSource, "Artist/t.mp3", sum)
	wantFail(t, "lib sourceID symlink", a, e)
	_ = os.Remove(srcDir)
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.Symlink(outLib, filepath.Join(srcDir, "Artist"))
	a, e = PublishTrack(context.Background(), s, l, testPublishSource, "Artist/t.mp3", sum)
	wantFail(t, "lib dir symlink", a, e)
	_ = os.Remove(filepath.Join(srcDir, "Artist"))
	_ = os.MkdirAll(filepath.Join(srcDir, "Artist"), 0o755)
	for _, target := range []string{outFile, filepath.Join(outLib, "missing.mp3")} {
		p := filepath.Join(srcDir, "Artist", "t.mp3")
		_ = os.Remove(p)
		_ = os.Symlink(target, p)
		a, e = PublishTrack(context.Background(), s, l, testPublishSource, "Artist/t.mp3", sum)
		wantFail(t, "lib dest symlink", a, e)
	}
	if entries, err := os.ReadDir(outLib); err != nil || len(entries) != 0 {
		t.Fatalf("outside dir touched: err=%v len=%d", err, len(entries))
	}

	// Case and Unicode aliases (coexisting, scratch, library).
	for _, tc := range []struct {
		entries []string
		want    string
	}{
		{[]string{"a.mp3", "A.mp3"}, "a.mp3"},
		{[]string{"Caf\u00e9.mp3", "Cafe\u0301.mp3"}, "Caf\u00e9.mp3"},
		{[]string{"Stra\u00dfe.mp3", "STRASSE.mp3"}, "Stra\u00dfe.mp3"},
	} {
		if has, err := checkDirEntryAliases(tc.entries, tc.want); err == nil || has {
			t.Fatalf("coexisting alias %v accepted", tc.entries)
		}
	}
	sA, lA := publishRoots(t)
	for _, tc := range [][2]string{
		{"Track.mp3", "track.mp3"}, {"Artist/s.mp3", "artist/s.mp3"},
		{"Cafe\u0301.mp3", "Caf\u00e9.mp3"}, {"R\u00e9sum\u00e9.mp3", "Re\u0301sume\u0301.mp3"}, {"STRASSE.mp3", "Stra\u00dfe.mp3"},
	} {
		_, h := writeFixture(t, sA, tc[0], data)
		a, e := PublishTrack(context.Background(), sA, lA, testPublishSource, tc[1], h)
		wantFail(t, "scratch alias "+tc[1], a, e)
	}
	sL, lL := publishRoots(t)
	for _, tc := range [][2]string{
		{"t.mp3", testPublishSource + "/T.mp3"}, {"Caf\u00e9.mp3", testPublishSource + "/Cafe\u0301.mp3"}, {"Stra\u00dfe.mp3", testPublishSource + "/STRASSE.mp3"},
	} {
		_, h := writeFixture(t, sL, tc[0], data)
		writeFixture(t, lL, tc[1], data)
		a, e := PublishTrack(context.Background(), sL, lL, testPublishSource, tc[0], h)
		wantFail(t, "library alias "+tc[0], a, e)
	}
	_, hSub := writeFixture(t, sL, "artist/s.mp3", data)
	_ = os.MkdirAll(filepath.Join(lL, testPublishSource, "Artist"), 0o755)
	a, e = PublishTrack(context.Background(), sL, lL, testPublishSource, "artist/s.mp3", hSub)
	wantFail(t, "library subdir alias", a, e)
	sSrc, lSrc := publishRoots(t)
	_, hSrc := writeFixture(t, sSrc, "t.mp3", data)
	_ = os.MkdirAll(filepath.Join(lSrc, "Spotify-Deemix"), 0o755)
	a, e = PublishTrack(context.Background(), sSrc, lSrc, testPublishSource, "t.mp3", hSrc)
	wantFail(t, "library sourceID alias", a, e)
}

func TestPublishTrackSourceInterruptionAndValidation(t *testing.T) {
	s, l := publishRoots(t)
	good := []byte("verified")
	_, goodSum := writeFixture(t, s, "good.mp3", good)
	writeFixture(t, s, "t.m4a", good) // Must still be refused for Spotify even with matching bytes.
	writeFixture(t, s, "corrupt.mp3", []byte("bad"))
	a, e := PublishTrack(context.Background(), s, l, testPublishSource, "corrupt.mp3", goodSum)
	wantFail(t, "corrupt scratch", a, e)
	if _, err := os.Lstat(filepath.Join(l, testPublishSource, "corrupt.mp3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("corrupt scratch left published audio")
	}
	writeFixture(t, l, testPublishSource+"/corrupt.mp3", good)
	a, e = PublishTrack(context.Background(), s, l, testPublishSource, "corrupt.mp3", goodSum)
	wantFail(t, "corrupt scratch with matching dest", a, e)

	_, emptySum := writeFixture(t, s, "empty.mp3", nil)
	_ = os.MkdirAll(filepath.Join(s, "dir.mp3"), 0o755)
	a, e = PublishTrack(context.Background(), s, l, testPublishSource, "empty.mp3", emptySum)
	wantFail(t, "empty scratch", a, e)
	a, e = PublishTrack(context.Background(), s, l, testPublishSource, "dir.mp3", goodSum)
	wantFail(t, "dir scratch", a, e)
	if err := unix.Mkfifo(filepath.Join(s, "pipe.mp3"), 0600); err == nil {
		a, e = PublishTrack(context.Background(), s, l, testPublishSource, "pipe.mp3", goodSum)
		wantFail(t, "fifo scratch", a, e)
	} else if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("mkfifo: %v", err)
	}

	// Cancel at every ctx.Err() checkpoint (start, walk, mid-copy, pre-install), then retry.
	sC, lC := publishRoots(t)
	payload := bytes.Repeat([]byte("chunk-data-12345"), 6*1024)
	_, sum := writeFixture(t, sC, "sub/track.flac", payload)
	dest := filepath.Join(lC, testPublishSource, "sub", "track.flac")
	succeededAt := 0
	for limit := 1; limit <= 32; limit++ {
		baseCtx, cancel := context.WithCancel(context.Background())
		added, err := PublishTrack(&cancelOnErr{Context: baseCtx, cancel: cancel, limit: limit}, sC, lC, testPublishSource, "sub/track.flac", sum)
		cancel()
		if err == nil {
			succeededAt = limit
			if !added {
				t.Fatal("expected added=true on uncanceled retry")
			}
			break
		}
		if !errors.Is(err, context.Canceled) || added {
			t.Fatalf("limit=%d: want canceled, got added=%v err=%v", limit, added, err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("limit=%d: left destination", limit)
		}
		assertNoTemps(t, filepath.Dir(dest))
	}
	if succeededAt < 6 {
		t.Fatalf("expected copy and pre-install cancel checkpoints, got %d", succeededAt)
	}
	if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("retried bytes mismatch: err=%v", err)
	}

	// Root, sourceID, sha256, and staged/partial/non-mp3-flac relative path validation.
	subL, subS := filepath.Join(s, "n-lib"), filepath.Join(l, "n-scr")
	_ = errors.Join(os.MkdirAll(subL, 0o755), os.MkdirAll(subS, 0o755))
	for _, p := range [][2]string{{s, s}, {s, subL}, {subS, l}, {"rel", l}, {s + "/", l}, {filepath.Join(s, "missing"), l}} {
		a, e := PublishTrack(context.Background(), p[0], p[1], testPublishSource, "good.mp3", goodSum)
		wantFail(t, "roots", a, e)
	}
	for _, id := range []string{"", ".", "..", ".hidden", ".udl-src", "a/b", "bad space", "s.part", "s.tmp", "s.sync-conflict-1"} {
		a, e := PublishTrack(context.Background(), s, l, id, "good.mp3", goodSum)
		wantFail(t, "sourceID "+id, a, e)
	}
	for _, h := range []string{"", "abcd", strings.ToUpper(goodSum), strings.Repeat("g", 64)} {
		a, e := PublishTrack(context.Background(), s, l, testPublishSource, "good.mp3", h)
		wantFail(t, "sha256 "+h, a, e)
	}
	for _, rel := range []string{
		"", ".", "..", "../e.mp3", "/a.mp3", "a//b.mp3", "a/../b.mp3", "a\\b.mp3", "a\nb.mp3",
		".udl-publish-1/t.mp3", ".stversions/t.mp3", ".DS_Store", "._t.mp3", ".syncthing.t.mp3.tmp",
		"t.sync-conflict-1.mp3", "t.mp3.part", "t.mp3.partial", "t.mp3.tmp", "t.mp3.temp", "t.mp3.ytdl",
		"t.mp3.crdownload", "t.mp3.part-frag12", "t.mp3.udl.bak", "t.m4a", "t.lrc", "noext", ".mp3", "...mp3",
	} {
		a, e := PublishTrack(context.Background(), s, l, testPublishSource, rel, goodSum)
		wantFail(t, "rel "+rel, a, e)
	}
}
