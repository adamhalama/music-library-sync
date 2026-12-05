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

func TestTUISyncLongTrackSkipUpdatesConfirmedExecution(t *testing.T) {
	const sourceID = "source-a"
	model := tuiSyncModel{interactiveTracker: newTUISyncRunTracker()}
	model.interactiveTracker.ConfirmSelection(newTUIInteractiveSelectionState(tuiPlanSelectRequestMsg{
		SourceID: sourceID,
		Rows: []engine.PlanRow{
			{Index: 1, RemoteID: "short", Status: engine.PlanRowMissingNew, Toggleable: true, SelectedByDefault: true},
			{Index: 2, RemoteID: "long", Status: engine.PlanRowMissingNew, Toggleable: true, SelectedByDefault: true},
		},
		DownloadOrder: engine.DownloadOrderOldestFirst,
	}))
	model, _ = model.Update(tuiSyncEventMsg{Event: output.Event{
		Event: output.EventSoundCloudLongTrack, SourceID: sourceID,
		Details: map[string]any{"track": engine.SoundCloudLongTrack{ID: "long"}},
	}})
	rows := model.interactiveTracker.SourceSnapshot(sourceID).rows
	if rows[1].RuntimeStatus != tuiTrackStatusSkipped || rows[1].ExecutionSlot != 0 || rows[0].ExecutionSlot != 1 {
		t.Fatalf("unexpected rows after duration skip: %+v", rows)
	}
	model.interactiveTracker.ObserveEvent(output.Event{
		Event: output.EventTrackDone, SourceID: sourceID, Details: map[string]any{"index": 1},
	}, nil, "", false)
	selected, downloaded, skipped, _, percent := model.interactiveTracker.AggregateCounts(true)
	if selected != 2 || downloaded != 1 || skipped != 1 || percent != 100 {
		t.Fatalf("unexpected completion: selected=%d downloaded=%d skipped=%d progress=%v", selected, downloaded, skipped, percent)
	}
}

func TestTUIFreeDLFailedCaptureKeepsLongTrackList(t *testing.T) {
	model := tuiFreeDLModel{phase: tuiFreeDLPhaseCapturing}
	model, cmd := model.Update(tuiFreeDLCaptureMsg{Result: engine.SyncResult{
		Failed:            1,
		SkippedLongTracks: []engine.SoundCloudLongTrack{{ID: "long"}},
	}})
	if model.phase != tuiFreeDLPhaseFailed || model.err == nil || cmd != nil || len(model.captureResult.SkippedLongTracks) != 1 {
		t.Fatalf("unexpected capture completion: phase=%s err=%v result=%+v", model.phase, model.err, model.captureResult)
	}
}
