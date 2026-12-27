package recentlikes

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/engine"
)

func TestCommittedHandoff(t *testing.T) {
	audio := generateTestAudio(t, ".mp3", "3")
	env, f := newBatchCLIFixture(t, audio)
	ctx := context.Background()
	call := func(want bool, input string, args ...string) []byte {
		t.Helper()
		var b bytes.Buffer
		err := run(ctx, append([]string{"--config", f.config(), "handoff"}, args...), strings.NewReader(input), &b, io.Discard, f)
		if (err == nil) != want || (!want && b.Len() != 0) {
			t.Fatalf("%v: %v (%d bytes)", args, err, b.Len())
		}
		return b.Bytes()
	}
	if !bytes.Contains(call(true, "", "manifest"), []byte(`"batches":[]`)) {
		t.Fatal("expected empty manifest")
	}
	out, events, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
	if code != 0 {
		t.Fatal(events)
	}
	_, rev := parseListing(t, out)
	_, events, code = f.run(ctx, selection(rev, "909"), "publish", "soundcloud-likes", "--selection-stdin", "--recent-batch")
	if code != 0 {
		t.Fatal(events)
	}
	f.requests = nil
	path := f.write("handoff.json", string(call(true, "", "manifest")))
	m, err := engine.ReadRecentManifest(path)
	if err != nil || len(m.Batches) != 1 || len(m.Batches[0].Window) < 3 || len(m.Files) != 1 {
		t.Fatalf("manifest %#v %v", m, err)
	}
	media := m.Files["909"]
	call(false, "", "file", "907", media.SHA256)
	call(false, "", "file", "909", strings.Repeat("a", 64))
	if !bytes.Equal(call(true, "", "file", "909", media.SHA256), audio) {
		t.Fatal("wrong bytes")
	}
	a := arrival{ID: "909", Path: filepath.Join("/Music", media.Path), Size: media.Size, SHA256: media.SHA256}
	ack := func(ok bool, item arrival) {
		b, _ := json.Marshal(map[string]any{"version": 1, "items": []arrival{item}})
		call(ok, string(b), "ack")
	}
	bad := a
	bad.Size++
	ack(false, bad)
	ack(true, a)
	blocked := a
	blocked.Blocked = true
	ack(true, blocked)
	if !bytes.Contains(call(true, "", "catalog"), []byte(`"blocked":true`)) {
		t.Fatal("missing refusal")
	}
	imported := a
	imported.ContentKey = strings.Repeat("b", 64)
	ack(true, imported)
	ack(true, a)
	bad = imported
	bad.ContentKey = strings.Repeat("e", 64)
	ack(false, bad)
	var c handoffCatalog
	if err := json.Unmarshal(call(true, "", "catalog"), &c); err != nil || c.Arrivals["909"] != imported {
		t.Fatalf("receipt lost: %v", err)
	}
	audio[0] ^= 1
	if err := os.WriteFile(filepath.Join(env.libRoot, media.Path), audio, 0600); err != nil {
		t.Fatal(err)
	}
	call(false, "", "file", "909", media.SHA256)
	writeFileMode(t, env.archiveFile, "soundcloud 908\n", 0600)
	call(false, "", "manifest")
	if len(f.requests) > 0 {
		t.Fatal("unexpected network")
	}
}

func TestSeparateServerLibrary(t *testing.T) {
	env := newBatchTestEnv(t)
	cfg := env.cfg
	cfg.History.ExistingLibrary = env.libRoot
	cfg.History.LibraryRoots = []string{t.TempDir()}
	dest, err := filepath.EvalSymlinks(cfg.History.LibraryRoots[0])
	if err != nil {
		t.Fatal(err)
	}
	cfg.History.LibraryRoots[0] = dest
	writeFileMode(t, filepath.Join(env.libRoot, "First [999].mp3"), "one", 0600)
	h, err := loadHistory(cfg)
	if err != nil || !h.hasFile(makeTrack(999, "changed", 3000)) {
		t.Fatalf("legacy file lost: %v", err)
	}
	cfg.History.ExistingLibrary = t.TempDir()
	if _, err := loadHistory(cfg); err == nil {
		t.Fatal("accepted unavailable legacy library")
	}
}
