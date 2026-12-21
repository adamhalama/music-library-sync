package cli

import (
	"encoding/json"
	"fmt"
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
