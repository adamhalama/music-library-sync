package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/changes"
)

func TestRekordboxChangesComparesFilesWithoutConfig(t *testing.T) {
	dir := t.TempDir()
	since, to := filepath.Join(dir, "since.json"), filepath.Join(dir, "to.json")
	sequence := int64(11)
	base := bridge.LibrarySnapshot{
		Version: bridge.SnapshotVersion, SchemaSHA256: "schema", LocalUpdateCount: 10,
		Tables: map[string]bridge.SnapshotTable{"djmdCue": {Rows: map[string]bridge.SnapshotRow{}}},
		ANLZ:   map[string]string{},
	}
	if err := changes.Save(since, base); err != nil {
		t.Fatal(err)
	}
	base.Tables["djmdCue"].Rows["new-cue"] = bridge.SnapshotRow{Hash: "new", LocalUSN: &sequence}
	base.LocalUpdateCount = sequence
	if err := changes.Save(to, base); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			var out bytes.Buffer
			app := &AppContext{IO: IOStreams{Out: &out, ErrOut: &bytes.Buffer{}}}
			root := newRootCommand(app)
			args := []string{"--config", filepath.Join(dir, "missing.yaml"), "rekordbox", "changes", "--since", since, "--to", to}
			if format == "json" {
				args = append(args, "--json")
			}
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if format == "text" {
				if !strings.Contains(out.String(), "djmdCue added new-cue (counter caught)") {
					t.Fatalf("output: %s", &out)
				}
				return
			}
			var report changes.Report
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			rows := report.Tables["djmdCue"]
			if len(rows) != 1 || rows[0].UUID != "new-cue" || !rows[0].CounterCaught {
				t.Fatalf("report: %+v", report)
			}
		})
	}
}
