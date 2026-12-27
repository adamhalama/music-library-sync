package cli

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func discoveryRevision(t *testing.T, out, source string, ids, statuses []string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != len(ids)+1 {
		t.Fatalf("incomplete discovery %q", out)
	}
	for i, line := range lines {
		var event struct {
			Type, SourceID, SpotifyID, SoundCloudID, Status, Revision string
			Count, Position, DurationMs                               int
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.SourceID != source {
			t.Fatalf("invalid event %s", line)
		}
		if i == len(ids) {
			if event.Type != "complete" || event.Count != i || len(event.Revision) != 64 {
				t.Fatalf("invalid completion %s", line)
			}
			return event.Revision
		}
		if event.Type != "row" || event.Position != i+1 || event.Status != statuses[i] || event.SpotifyID+event.SoundCloudID != ids[i] || event.Status == "new" && event.DurationMs <= 0 {
			t.Fatalf("invalid row %s", line)
		}
	}
	t.Fatal("missing completion")
	return ""
}

func selectionJSON(revision string, ids ...string) string {
	data, _ := json.Marshal(ids)
	return fmt.Sprintf(`{"revision":%q,"ids":%s}`, revision, data)
}

func TestPublicationSelectionInput(t *testing.T) {
	for _, input := range []string{"", "null", "[]", "{}", `{"revision":"r","ids":[]}`, `{"revision":"r","ids":["x"],"ids":["y"]}`, `{"revision":"r","ids":["x"],"all":true}`, `{"revision":"r","ids":["x"]}{}`, `{"revision":"r","ids":[1]}`, selectionJSON("r", "x") + strings.Repeat(" ", 1<<20)} {
		if _, _, err := readSelection(strings.NewReader(input)); err == nil {
			t.Fatalf("accepted invalid input")
		}
	}
}

// Compare the entire wire shape, including omitted measurements. Downloader
// output, paths and source metadata must never be copied into progress events.
func checkTransferEvents(t *testing.T, raw, source, provider, id, outcome string, size int) {
	t.Helper()
	base := map[string]any{"type": "progress", "sourceId": source, provider: id, "phase": "starting"}
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) < 2 {
		t.Fatal(raw)
	}
	last := 0
	for i, line := range lines {
		var got map[string]any
		if json.Unmarshal([]byte(line), &got) != nil {
			t.Fatal(line)
		}
		switch {
		case i == 0:
		case i == len(lines)-1:
			base["phase"] = "finished"
			base["outcome"] = outcome
			if size > 0 {
				if last != size {
					t.Fatalf("last measured bytes %d, want %d", last, size)
				}
				if outcome == "success" {
					base["totalBytes"] = float64(size)
				}
			}
		default:
			n, ok := got["bytes"].(float64)
			if !ok || n <= float64(last) || n > float64(size) {
				t.Fatal(raw)
			}
			last = int(n)
			base["phase"] = "downloading"
			base["bytes"] = float64(last)
		}
		if !reflect.DeepEqual(got, base) {
			t.Fatalf("progress %s, want %v", line, base)
		}
	}
}
