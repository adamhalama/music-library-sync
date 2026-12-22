package sourceimport

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
)

func TestReserveSkipsTakenDatesAndRepeatedLocalHour(t *testing.T) {
	approval := engine.LikesApproval{Digest: "one", Feed: []string{"12", "11"}, Tracks: []engine.ApprovedLike{{SoundCloudID: "11", Position: 2}, {SoundCloudID: "12", Position: 1}}}
	now := time.Date(2026, 11, 21, 0, 30, 0, 900_000_000, time.UTC)
	var l SlotLedger
	if err := l.Reserve(approval, Collection{Taken: []string{"2026-11-21T00:30:01.900Z"}}, engine.VerifiedLikes{}, now, time.UTC); err != nil {
		t.Fatal(err)
	}
	slots := l.Batches[0].Slots
	if slots[0].CreatedAt != "2026-11-21T00:30:02.900Z" || slots[1].CreatedAt != "2026-11-21T00:30:03.900Z" {
		t.Fatalf("%+v", slots)
	}
	// Reserving the same approval again never moves its slots.
	if err := l.Reserve(approval, Collection{}, engine.VerifiedLikes{}, now.Add(time.Hour), time.UTC); err != nil || len(l.Batches) != 1 {
		t.Fatal(l, err)
	}

	loc, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		t.Skip(err)
	}
	for hour, ok := range map[int]bool{23: true, 0: false, 1: false, 2: true} {
		at := time.Date(2026, 10, 25, hour, 30, 0, 0, time.UTC)
		if hour == 23 {
			at = at.Add(-24 * time.Hour)
		}
		var fresh SlotLedger
		if err := fresh.Reserve(approval, Collection{}, engine.VerifiedLikes{}, at, loc); (err == nil) != ok || !ok && len(fresh.Batches) != 0 {
			t.Fatalf("%s: %v", at, err)
		}
	}
}

// Ledgers written before recent batches existed must keep their exact bytes.
func TestApprovalLedgerEncodingIsUnchanged(t *testing.T) {
	a := engine.LikesApproval{Version: 1}
	data, err := json.Marshal(SlotBatch{Approval: &a, Slots: []Slot{}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"approval":{"version":1,"sourceId":"","url":"","library":"","revision":"","feed":null,"tracks":null,"digest":""},"slots":[]}`
	if string(data) != want {
		t.Fatalf("%s", data)
	}
	if (SlotLedger{}).validBatch(SlotBatch{}) || (SlotLedger{}).validBatch(SlotBatch{Approval: &a, Recent: &engine.RecentBatch{}}) {
		t.Fatal("accepted a batch without exactly one selection")
	}
}
