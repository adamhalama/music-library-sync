package changes

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
)

func TestCompare(t *testing.T) {
	counter := func(value int64) *int64 { return &value }
	row := func(hash string, sequence *int64) bridge.SnapshotRow {
		return bridge.SnapshotRow{Hash: hash, LocalUSN: sequence}
	}
	before := bridge.LibrarySnapshot{
		Version: 1, SchemaSHA256: "schema", LocalUpdateCount: 10,
		Tables: map[string]bridge.SnapshotTable{"djmdCue": {Rows: map[string]bridge.SnapshotRow{
			"changed": row("old", counter(10)), "physical": row("old", counter(10)),
			"raw": row("old", counter(10)), "null": row("old", nil),
			"tombstone": row("old", counter(9)), "bookkeeping": row("same", counter(9)),
			"ahead": row("old", counter(11)), "regressed": row("old", counter(13)),
		}}},
		ANLZ:                  map[string]string{"same.DAT": "x", "removed.DAT": "x", "changed.DAT": "x"},
		MasterPlaylistsSHA256: "old XML",
	}
	after := bridge.LibrarySnapshot{
		Version: 1, SchemaSHA256: "schema", LocalUpdateCount: 14,
		Tables: map[string]bridge.SnapshotTable{"djmdCue": {Rows: map[string]bridge.SnapshotRow{
			"added": row("new", counter(12)), "changed": row("new", counter(11)),
			"added-deleted": {Hash: "new", Deleted: true, LocalUSN: counter(14)},
			"raw":           row("new", counter(10)), "null": row("new", nil),
			"tombstone":   {Hash: "new", Deleted: true, LocalUSN: counter(13)},
			"bookkeeping": row("same", counter(14)), "ahead": row("new", counter(11)),
			"regressed": row("new", counter(12)), "unregistered": row("new", counter(15)),
		}}},
		ANLZ:                  map[string]string{"same.DAT": "x", "changed.DAT": "y", "new.DAT": "z"},
		MasterPlaylistsSHA256: "new XML",
	}
	got, err := Compare(before, after)
	if err != nil {
		t.Fatal(err)
	}
	wantRows := []RowChange{
		{UUID: "added", Kind: "added", CounterCaught: true, AfterUSN: counter(12)},
		{UUID: "added-deleted", Kind: "deleted", CounterCaught: true, AfterUSN: counter(14), Tombstoned: true},
		{UUID: "ahead", Kind: "changed", BeforeUSN: counter(11), AfterUSN: counter(11)},
		{UUID: "changed", Kind: "changed", CounterCaught: true, BeforeUSN: counter(10), AfterUSN: counter(11)},
		{UUID: "null", Kind: "changed"},
		{UUID: "physical", Kind: "deleted", BeforeUSN: counter(10)},
		{UUID: "raw", Kind: "changed", BeforeUSN: counter(10), AfterUSN: counter(10)},
		{UUID: "regressed", Kind: "changed", BeforeUSN: counter(13), AfterUSN: counter(12)},
		{UUID: "tombstone", Kind: "deleted", CounterCaught: true, BeforeUSN: counter(9), AfterUSN: counter(13), Tombstoned: true},
		{UUID: "unregistered", Kind: "added", AfterUSN: counter(15)},
	}
	if !reflect.DeepEqual(got.Tables["djmdCue"], wantRows) {
		t.Fatalf("rows: %+v", got.Tables["djmdCue"])
	}
	wantFiles := []FileChange{
		{Path: "masterPlaylists6.xml", Kind: "changed"},
		{Path: "share/changed.DAT", Kind: "changed"},
		{Path: "share/new.DAT", Kind: "added"},
		{Path: "share/removed.DAT", Kind: "deleted"},
	}
	if !reflect.DeepEqual(got.Files, wantFiles) {
		t.Fatalf("files: %+v", got.Files)
	}
	after.SchemaSHA256 = "another schema"
	if _, err := Compare(before, after); err == nil || !strings.Contains(err.Error(), "schema fingerprint differs") {
		t.Fatalf("schema error: %v", err)
	}
}

func TestSaveAndLoadDoNotReplaceAnExistingSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshots", "saved.json")
	base := bridge.LibrarySnapshot{Version: bridge.SnapshotVersion}
	if err := Save(path, base); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, bridge.LibrarySnapshot{Version: 999}); !os.IsExist(err) {
		t.Fatalf("save error: %v", err)
	}
	loaded, err := Load(path)
	if err != nil || loaded.Version != base.Version {
		t.Fatalf("load: %+v, %v", loaded, err)
	}
}
