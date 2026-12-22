package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
)

type likesDiscoveryEvent struct {
	Type         string `json:"type"`
	SourceID     string `json:"sourceId"`
	SoundCloudID string `json:"soundcloudId"`
	Status       string `json:"status"`
	Revision     string `json:"revision"`
	Phase        string `json:"phase"`
}

func decodeLikesEvents(t *testing.T, data []byte) []likesDiscoveryEvent {
	t.Helper()
	var events []likesDiscoveryEvent
	dec := json.NewDecoder(bytes.NewReader(data))
	for dec.More() {
		var ev likesDiscoveryEvent
		if err := dec.Decode(&ev); err != nil {
			t.Fatalf("decode event: %v\n%s", err, data)
		}
		events = append(events, ev)
	}
	return events
}

func TestLikesSelectionOrder(t *testing.T) {
	j := likesFixture(t, "1", "2", "3", "4", "5")
	j.State = []byte("soundcloud 3 3.mp3\n")

	var discoverBuf bytes.Buffer
	probeCounts := map[string]int{}
	stubTrackDuration(t, func(_ context.Context, track SoundCloudRemoteTrack) (float64, string) {
		if track.ID == "3" {
			t.Fatalf("confirmed present track 3 must not be probed")
		}
		if j.request.Discover && track.ID == "2" && !bytes.Contains(discoverBuf.Bytes(), []byte(`"soundcloudId":"1"`)) {
			t.Fatal("metadata buffered until end of discovery")
		}
		probeCounts[track.ID]++
		switch track.ID {
		case "2":
			return 1200, "Title Two"
		case "4":
			return 1200.1, "Title Four Long"
		case "5":
			return 42.5, "Title Five"
		default:
			return 0, "Unknown"
		}
	})

	discoverReq, err := NewPublicationRequest(j.Source, "", nil, &discoverBuf)
	if err != nil {
		t.Fatal(err)
	}
	j.request = discoverReq
	if _, err := j.Run(context.Background()); err != nil {
		t.Fatalf("discover failed: %v", err)
	}
	events := decodeLikesEvents(t, discoverBuf.Bytes())
	if len(events) != 6 || events[0].Status != "unknown" || events[1].Status != "new" || events[2].Status != "present" || events[3].Status != "long" || events[5].Type != "complete" {
		t.Fatal(events)
	}
	revision := events[len(events)-1].Revision
	if len(revision) != 64 {
		t.Fatalf("missing revision: %+v", events)
	}

	probeCounts = map[string]int{}
	var progressBuf bytes.Buffer
	selectReq, err := NewPublicationRequest(j.Source, revision, []string{"2", "5"}, &progressBuf)
	if err != nil {
		t.Fatal(err)
	}
	j.request = selectReq

	var downloads []string
	j.Download = func(_ context.Context, s config.Source) error {
		id := filepath.Base(s.URL)
		downloads = append(downloads, id)
		writeLike(t, s, id)
		return nil
	}
	j.PublishTrack = func(_ context.Context, dir, dest, source, rel, sum string) (bool, error) {
		return true, os.Link(filepath.Join(dir, rel), filepath.Join(dest, rel))
	}

	result, err := j.Run(context.Background())
	if err != nil {
		t.Fatalf("selected publish failed: %v", err)
	}
	for _, id := range []string{"1", "2", "4", "5"} {
		if probeCounts[id] != 1 {
			t.Fatalf("probe count for %s = %d, want 1", id, probeCounts[id])
		}
	}
	if !slices.Equal(downloads, []string{"5", "2"}) {
		t.Fatalf("downloads = %v, want [5 2]", downloads)
	}
	prog := decodeLikesEvents(t, progressBuf.Bytes())
	wantProg := []struct{ id, phase string }{
		{"5", "starting"},
		{"5", "downloading"},
		{"5", "finished"},
		{"2", "starting"},
		{"2", "downloading"},
		{"2", "finished"},
	}
	if len(prog) != len(wantProg) {
		t.Fatalf("progress events = %+v, want %+v", prog, wantProg)
	}
	for i, want := range wantProg {
		if prog[i].Type != "progress" || prog[i].SourceID != LikesSourceID || prog[i].SoundCloudID != want.id || prog[i].Phase != want.phase {
			t.Fatalf("progress[%d] = %+v, want %+v", i, prog[i], want)
		}
	}
	if result.SourceID != LikesSourceID || len(result.Tracks) != 2 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.Tracks[0].SoundCloudID != "2" || result.Tracks[0].Position != 2 || result.Tracks[0].Title != "Title Two" || result.Tracks[0].Outcome != "new" || result.Tracks[0].Publication != "published" {
		t.Fatalf("track 0 = %+v", result.Tracks[0])
	}
	if result.Tracks[1].SoundCloudID != "5" || result.Tracks[1].Position != 5 || result.Tracks[1].Title != "Title Five" || result.Tracks[1].Outcome != "new" || result.Tracks[1].Publication != "published" {
		t.Fatalf("track 1 = %+v", result.Tracks[1])
	}
}
