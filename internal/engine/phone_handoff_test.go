package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
)

func TestPhoneHandoffRecovery(t *testing.T) {
	cfg, src, _, _, _ := phoneSetFixture(t)
	root := cfg.Defaults.StateDir
	cfg.LibrarySync = &config.LibrarySyncConfig{Root: filepath.Join(root, "published")}
	h, err := LocalPhoneHistory(cfg, src)
	if err != nil {
		t.Fatal(err)
	}
	update := func(h PhoneHistory, init bool) error {
		data, _ := json.Marshal(h)
		return UpdatePhoneHistory(cfg, src, bytes.NewReader(data), init)
	}
	if update(h, true) != nil || update(h, true) == nil {
		t.Fatal("ledger must be created exactly once")
	}
	h.IDs = []string{"404"}
	if err := update(h, false); err != nil {
		t.Fatal(err)
	}
	h.Binding = strings.Repeat("a", 64)
	if update(h, false) == nil {
		t.Fatal("accepted different playlist")
	}
	r, _ := NewPublicationRequest(src, "", nil, io.Discard)
	if err := r.BindPhone(cfg, src); err != nil {
		t.Fatal(err)
	}
	if !r.PhoneKnown["101"] || !r.PhoneKnown["202"] || !r.PhoneKnown["404"] || r.phoneApproval(map[string]int{"202": 1}) == nil {
		t.Fatal("old ID re-enabled")
	}
	f := VerifiedTrack{SpotifyPlaylistTrack: SpotifyPlaylistTrack{ID: "303", Position: 2}, Media: VerifiedMedia{Path: "new.mp3", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}}
	part := filepath.Join(src.TargetDir, f.Media.Path)
	if err := os.WriteFile(part, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if PreparePhoneFile(cfg, src, f) == nil {
		t.Fatal("unapproved recording")
	}
	if err := r.phoneApproval(map[string]int{"303": 2}); err != nil {
		t.Fatal(err)
	}
	if err := PreparePhoneFile(cfg, src, f); err != nil {
		t.Fatal(err)
	}
	if l, err := recoverPhone(cfg, src); err != nil || len(l.Files) != 0 {
		t.Fatal("unpublished file visible")
	}
	dst := publishedPhoneRoot(cfg, src)
	if err := os.MkdirAll(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(part, filepath.Join(dst, f.Media.Path)); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for i := 0; i < 2; i++ {
		buf.Reset()
		if err := PhoneHandoff(cfg, src, []string{"manifest"}, &buf); err != nil {
			t.Fatal(err)
		}
		var m PhoneManifest
		if strings.Contains(buf.String(), "hidden") || json.Unmarshal(buf.Bytes(), &m) != nil || !slices.Equal(m.Files, []PhoneFile{phoneTrack(f)}) {
			t.Fatal("bad recovery")
		}
	}
	buf.Reset()
	args := []string{"file", "303", f.Media.SHA256}
	if PhoneHandoff(cfg, src, args, &buf) != nil || buf.String() != "abc" {
		t.Fatal("missing verified bytes")
	}
	if err := os.WriteFile(part, []byte("xyz"), 0600); err != nil {
		t.Fatal(err)
	}
	if PhoneHandoff(cfg, src, args, io.Discard) == nil {
		t.Fatal("served altered file")
	}
}

func TestPhoneReceiveOnlyNew(t *testing.T) {
	for _, spotify := range []bool{false, true} {
		t.Run(fmt.Sprint(spotify), func(t *testing.T) {
			cfg, src, _, _, _ := phoneSetFixture(t)
			root := cfg.Defaults.StateDir
			id := "303"
			if spotify {
				src.ID = "spotify-demo"
				src.Type = config.SourceTypeSpotify
				src.Adapter.Kind = "deemix"
				src.Sync.AppendOnly = false
				src.StateFile = "demo.sync.spotdl"
				src.URL = "https://open.spotify.com/playlist/0123456789ABCDEFGHIJK9"
				id = "0123456789ABCDEFGHIJK0"
				if err := os.WriteFile(filepath.Join(root, src.StateFile), []byte("{\"songs\":[{\"song_id\":\"0123456789ABCDEFGHIJK1\"}]}\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg.Sources = []config.Source{src}
			state := filepath.Join(root, src.StateFile)
			old, _ := os.ReadFile(state)
			f := PhoneFile{ID: id, Position: 2, Path: "new.mp3", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}
			m := PhoneManifest{src.ID, PhoneBinding(src), []PhoneFile{f}}
			data, _ := json.Marshal(m)
			path, part, dest := filepath.Join(root, "manifest"), filepath.Join(root, "part"), filepath.Join(src.TargetDir, f.Path)
			write := func(path string, data []byte) {
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(path, data)
			write(part, []byte("bad"))
			if ReceivePhoneFile(cfg, src, path, id, part) == nil {
				t.Fatal("wrong bytes")
			}
			write(part, []byte("abc"))
			write(dest, []byte("abc"))
			if ReceivePhoneFile(cfg, src, path, id, part) == nil {
				t.Fatal("adopted existing file")
			}
			if err := os.Remove(dest); err != nil {
				t.Fatal(err)
			}
			write(receiptPath(state, f), data)
			if err := os.Link(part, dest); err != nil {
				t.Fatal(err)
			}
			if _, err := VerifiedPhoneImports(cfg, src, path); err == nil {
				t.Fatal("uncommitted history")
			}
			for i := 0; i < 2; i++ {
				if err := ReceivePhoneFile(cfg, src, path, id, "-"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := VerifiedPhoneImports(cfg, src, path); err != nil {
				t.Fatal(err)
			}
			current, err := os.ReadFile(state)
			if err != nil || !bytes.HasPrefix(current, old) {
				t.Fatal("changed old history")
			}
			if spotify {
				if !bytes.Equal(current, old) {
					t.Fatal("changed mixed history")
				}
				current, err = os.ReadFile(resolveSpotifyStateStore(state).WritePath)
			}
			if err != nil || bytes.Count(current, []byte(id)) != 1 {
				t.Fatal("history entry missing or repeated")
			}
			write(dest, []byte("xyz"))
			if _, err := VerifiedPhoneImports(cfg, src, path); err == nil {
				t.Fatal("altered file")
			}
		})
	}
}

func TestPhoneCrossVolume(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	part, dest := filepath.Join(root, "part"), filepath.Join(root, "dest.mp3")
	if err := os.WriteFile(part, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	f := PhoneFile{Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}
	otherVolume := func(string, string) error { return syscall.EXDEV }
	if err := linkPhonePart(part, dest, f, otherVolume); err != nil {
		t.Fatal(err)
	}
	if err := linkPhonePart(part, dest, f, otherVolume); !os.IsExist(err) {
		t.Fatal("clobbered file")
	}
	if err := os.WriteFile(part, []byte("xyz"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := linkPhonePart(part, dest+"2", f, otherVolume); err == nil {
		t.Fatal("copied changed bytes")
	}
	data, _ := os.ReadFile(dest)
	entries, _ := os.ReadDir(root)
	if string(data) != "abc" || len(entries) != 2 {
		t.Fatal("wrong file or leftover stage")
	}
}

func TestPhoneHistoryCompletesInterruptedSetAppend(t *testing.T) {
	cfg, src, _, _, _ := phoneSetFixture(t)
	root := cfg.Defaults.StateDir
	state := filepath.Join(root, src.StateFile)
	archive := filepath.Join(root, "set.archive.txt")
	f := PhoneFile{ID: "303", Position: 2, Path: "new.mp3", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}
	dest := filepath.Join(src.TargetDir, f.Path)
	record := receiptPath(state, f)
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := json.Marshal(PhoneManifest{src.ID, PhoneBinding(src), []PhoneFile{f}})
	write(record, data)
	write(dest, []byte("abc"))
	original, _ := os.Stat(dest)
	alias := src
	alias.StateFile = "alias.scdl"
	if err := os.Symlink(state, filepath.Join(root, alias.StateFile)); err != nil {
		t.Fatal(err)
	}
	manualTransfers := 0
	manual := func(src config.Source) sourceRunOutcome {
		runner := stageTestRunner(func(_ context.Context, spec ExecSpec) ExecResult {
			manualTransfers++
			audio := filepath.Join(spec.Dir, "manual.m4a")
			stageTestWrite(t, audio, "audio")
			stageTestWrite(t, spec.Args[len(spec.Args)-2], "soundcloud 404 "+audio+"\n")
			stageTestWrite(t, spec.Args[len(spec.Args)-1], "soundcloud 404\n")
			return ExecResult{}
		})
		syncer := NewSyncer(nil, runner, &captureEventEmitter{})
		track := soundCloudRemoteTrack{ID: "404", URL: "https://soundcloud.com/sample/track"}
		return syncer.runSoundCloudAppendOnly(context.Background(), cfg, src, stagedSCDLTestAdapter{}, src,
			&SoundCloudPreflight{PlannedDownloadCount: 1}, []soundCloudRemoteTrack{track}, DownloadOrderNewestFirst, SyncOptions{})
	}
	for _, path := range []string{archive, state} {
		prefix, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		row := "soundcloud 303"
		if path == state {
			row += " " + dest
		}
		// Interrupt after the receiver pins the boundary, then simulate a short write.
		write(dest, []byte("xyz"))
		if err := beginReceiverAppend(src, state, archive, f.ID, path == archive); err == nil {
			t.Fatal("appended with changed audio")
		}
		partial := append(bytes.Clone(prefix), row[:len(row)-2]...)
		write(path, partial)
		beforeState, beforeArchive := stageTestRead(t, state), stageTestRead(t, archive)
		for _, manualSource := range []config.Source{src, alias} {
			if manual(manualSource).Failed != 1 || manualTransfers != 0 ||
				stageTestRead(t, state) != beforeState || stageTestRead(t, archive) != beforeArchive {
				t.Fatalf("manual sync through %s ran before receiver recovery", manualSource.StateFile)
			}
		}
		if _, err := LocalPhoneHistory(cfg, src); err == nil {
			t.Fatal("exported partial history for changed audio")
		}
		if got, _ := os.ReadFile(path); !bytes.Equal(got, partial) {
			t.Fatal("changed partial row without matching bytes")
		}
		write(dest, []byte("abc"))
		h, err := LocalPhoneHistory(cfg, src)
		if err != nil || !slices.Contains(h.IDs, f.ID) || slices.Contains(h.IDs, "3") {
			t.Fatal("wrong history", h.IDs, err)
		}
		if got, _ := os.ReadFile(path); string(got) != string(prefix)+row+"\n" {
			t.Fatal("incorrect history after retry")
		}
	}
	if err := ReceivePhoneFile(cfg, src, record, f.ID, "-"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dest); err != nil || !os.SameFile(info, original) {
		t.Fatal("did not reuse installed file")
	}
	if _, err := VerifiedPhoneImports(cfg, src, record); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(root, alias.StateFile+".append.lock")
	write(legacy, nil)
	if manual(alias).Failed != 1 || manualTransfers != 0 {
		t.Fatal("ignored a manual lock beside the configured symlink")
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if manual(alias).Succeeded != 1 || manualTransfers != 1 {
		t.Fatal("manual sync did not resume after receiver recovery")
	}
	write(state+".append.lock", nil)
	if _, err := LocalPhoneHistory(cfg, src); err == nil {
		t.Fatal("ignored a manual sync in progress")
	}
	if info, err := os.Stat(state + ".append.lock"); err != nil || info.Size() != 0 {
		t.Fatal("modified a manual sync lock")
	}
}
