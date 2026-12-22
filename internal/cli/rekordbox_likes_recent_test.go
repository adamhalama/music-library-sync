package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/jaa/update-downloads/internal/fileops"
	"github.com/jaa/update-downloads/internal/rekordbox/sourceimport"
)

func TestImportLikesRecentManifestJSON(t *testing.T) {
	root, err := fileops.CanonicalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	write := func(name, body string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// The fake helper answers from files and can only read.
	python := write("python", fmt.Sprintf(`#!/bin/sh
if [ "$1" = "-c" ]; then
  printf 'test-version\n'
  exit 0
fi
IFS= read -r request
case "$request" in
  *'"op":"reserved_import_inspect"'*) /bin/cat '%[1]s/inspect.json';;
  *'"op":"analysis_inspect"'*) /bin/cat '%[1]s/analysis.json';;
  *) exit 1;;
esac
`, root), 0o700)
	write("inspect.json", `{"library_id":"1","contents":[],"taken":[],"uuids":[]}`, 0o600)
	cfg := write("config.yaml", fmt.Sprintf(`version: 1
defaults:
  state_dir: %[1]s/state
sources:
  - id: soundcloud-likes
    type: soundcloud
    target_dir: %[1]s/music
    url: https://soundcloud.com/example/likes
    state_file: likes.scdl
    adapter: {kind: scdl}
`, root), 0o600)
	rb := write("rekordbox.yaml", fmt.Sprintf("version: 1\ndefaults:\n  db_dir: %[1]s/rb\n  python_bin: %[2]s\n  backup_dir: %[1]s/backups\n", root, python), 0o600)
	song := write("music/one.mp3", "audio", 0o600)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("audio")))
	if err := os.MkdirAll(filepath.Join(root, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := write("recent.json", fmt.Sprintf(`{"version":1,"sourceId":"soundcloud-likes","url":"https://soundcloud.com/example/likes","library":"/srv/library",
"batches":[{"revision":"%[1]s","selected":[{"soundcloudId":"123","position":2}]}],"files":{"123":{"path":"one.mp3","size":5,"sha256":"%[1]s"}}}`, sum), 0o600)
	t.Setenv("PATH", filepath.Join(root, "no-tools"))

	run := func(args ...string) (int, string, error) {
		var out, errOut bytes.Buffer
		cmd := newRootCommand(&AppContext{IO: IOStreams{In: strings.NewReader(""), Out: &out, ErrOut: &errOut}})
		cmd.SetArgs(append([]string{"--config", cfg, "--rekordbox-config", rb, "rekordbox", "import-likes"}, args...))
		err := cmd.Execute()
		return mapExitCode(err), out.String(), err
	}
	type reply struct {
		DryRun   *bool                    `json:"dry_run"`
		Applied  *bool                    `json:"applied"`
		Receipts *[]map[string]any        `json:"receipts"`
		Analysis *struct{ Status string } `json:"analysis"`
	}
	var got reply
	code, out, err := run("--recent-manifest", manifest, "--analyse", "--dry-run", "--json")
	if code != exitcode.Success || json.Unmarshal([]byte(out), &got) != nil || got.DryRun == nil || !*got.DryRun || got.Receipts == nil || len(*got.Receipts) != 0 {
		t.Fatalf("%d %v\n%s", code, err, out)
	}
	for _, args := range [][]string{
		{"--analyse"},
		{"--recent-manifest", ""},
		{"--recent-manifest", manifest, "--approval", manifest},
		{"--recent-manifest", manifest, "--skip", "123"},
		{"--recent-manifest", manifest, "--json", "--no-input"},
	} {
		if code, out, err := run(args...); err == nil {
			t.Fatalf("%v succeeded: %d %s", args, code, out)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(root, "state")); err != nil || len(entries) != 0 {
		t.Fatalf("refused runs wrote state: %v %v", entries, err)
	}

	// Build the state left by an import whose reply was lost.
	m, err := engine.ReadRecentManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(root, "rb")
	ledger := sourceimport.SlotLedger{Version: 1, SourceID: engine.LikesSourceID, URL: m.URL, Library: m.Library, TargetDir: filepath.Join(root, "music"), DBDir: db, LibraryID: "1"}
	if err := ledger.ReserveRecent(m, sourceimport.Collection{}, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), time.UTC); err != nil {
		t.Fatal(err)
	}
	slot := ledger.Find("123")
	if err := slot.Bind(m.Files["123"]); err != nil {
		t.Fatal(err)
	}
	slot.State, slot.ContentID = sourceimport.SlotImported, "77"
	if err := ledger.Save(sourceimport.SlotLedgerPath(filepath.Join(root, "state", "likes.scdl"), db)); err != nil {
		t.Fatal(err)
	}
	write("inspect.json", fmt.Sprintf(`{"library_id":"1","contents":[{"id":"77","uuid":%q,"folder_path":%q,"created_at":%q,"stock_date":%q}],"taken":[%[3]q],"uuids":[%[1]q]}`,
		slot.RowUUID, song, slot.CreatedAt, slot.StockDate), 0o600)
	write("analysis.json", fmt.Sprintf(`{"key_notation":"classic","contents":[{"id":"77","path":%q,"uuid":%q,"analysis_data_path":"/PIONEER/USBANLZ/x/ANLZ0000.DAT","anlz_exists":true,"analysed":105}]}`, song, slot.RowUUID), 0o600)

	got = reply{}
	code, out, err = run("--recent-manifest", manifest, "--analyse", "--force", "--json")
	if code != exitcode.Success || json.Unmarshal([]byte(out), &got) != nil || got.Applied == nil || *got.Applied || got.Receipts == nil || len(*got.Receipts) != 1 || got.Analysis == nil || got.Analysis.Status != "complete" {
		t.Fatalf("%d %v\n%s", code, err, out)
	}
	want := fmt.Sprintf(`{"contentKey":"%x","path":%q,"sha256":%q,"size":5,"soundcloudId":"123"}`, sha256.Sum256([]byte(slot.RowUUID)), song, sum)
	if receipt, _ := json.Marshal((*got.Receipts)[0]); string(receipt) != want {
		t.Fatalf("%s\nwant %s", receipt, want)
	}

	// A failed analysis changes the exit code, not the receipts.
	write("analysis.json", `broken`, 0o600)
	got = reply{}
	code, out, _ = run("--recent-manifest", manifest, "--analyse", "--force", "--json")
	if code != exitcode.PartialSuccess || json.Unmarshal([]byte(out), &got) != nil || got.Receipts == nil || len(*got.Receipts) != 1 || got.Analysis == nil || got.Analysis.Status != "failed" {
		t.Fatalf("%d\n%s", code, out)
	}
}
