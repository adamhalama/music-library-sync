package cli

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/output"
)

func TestTUISyncLongTrackListPersistsAfterRun(t *testing.T) {
	var model tuiSyncModel
	tracks := []engine.SoundCloudLongTrack{
		{SourceID: "test-source", Title: "Extended Mix", Duration: 3529, URL: "https://soundcloud.com/artist/extended-mix"},
		{SourceID: "test-source", Title: "Live Set", Duration: 3610, URL: "https://soundcloud.com/artist/live-set"},
	}
	for _, track := range tracks {
		model, _ = model.Update(tuiSyncEventMsg{Event: output.Event{
			Event: output.EventSoundCloudLongTrack, SourceID: track.SourceID,
			Message: "[skip] " + track.String(), Details: map[string]any{"track": track},
		}})
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if modal := model.longTrackList.modal(model.result); modal == nil || !strings.Contains(modal.Lines[0], tracks[0].String()) {
		t.Fatalf("missing live skip details: %+v", modal)
	}
	model, _ = model.Update(tuiSyncDoneMsg{Result: engine.SyncResult{SkippedLongTracks: tracks}})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	if modal := model.longTrackList.modal(model.result); modal == nil || !strings.Contains(modal.Lines[0], tracks[1].String()) {
		t.Fatalf("missing skip details from run summary: %+v", modal)
	}
}
