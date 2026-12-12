package cli

import (
	"fmt"

	"github.com/jaa/update-downloads/internal/engine"
)

type tuiLongTrackList struct {
	open  bool
	index int
}

func (list *tuiLongTrackList) handleKey(key string, count int) bool {
	if count == 0 {
		return false
	}
	if key == "s" {
		list.open = !list.open
		return true
	}
	if !list.open {
		return false
	}
	switch key {
	case "esc":
		list.open = false
	case "up", "k":
		list.index = max(0, list.index-1)
	case "down", "j":
		list.index = min(count-1, list.index+1)
	}
	return true
}

func (list tuiLongTrackList) modal(result engine.SyncResult) *tuiModalState {
	if !list.open || len(result.SkippedLongTracks) == 0 {
		return nil
	}
	index := min(list.index, len(result.SkippedLongTracks)-1)
	return &tuiModalState{
		Title: fmt.Sprintf("SoundCloud tracks over 20 minutes (%d/%d)", index+1, len(result.SkippedLongTracks)),
		Lines: []string{result.SkippedLongTracks[index].String(), "", "j/k: next/previous   s/esc: close"},
		Tone:  "info",
	}
}

func tuiSyncIssueLines(result engine.SyncResult) []string {
	var lines []string
	if count := len(result.SkippedLongTracks); count > 0 {
		lines = append(lines, fmt.Sprintf("%d over 20 minutes skipped (s: view list)", count))
	}
	for _, renamed := range result.RenamedOnClash {
		lines = append(lines, renamed.String())
	}
	return lines
}
