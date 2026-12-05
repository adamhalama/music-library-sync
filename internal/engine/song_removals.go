package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
	"github.com/jaa/update-downloads/internal/songchange"
)

type pendingRemoval struct {
	item songchange.Item
	file os.FileInfo
}

func localSong(root, value string) (string, os.FileInfo) {
	if value == "" {
		return "", nil
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(root, value)
	}
	value, err := filepath.Abs(value)
	if err != nil || !isMediaExt(strings.ToLower(filepath.Ext(value))) {
		return "", nil
	}
	// Resolve aliases in the parent and refuse a symlink at the file itself.
	parent, err := filepath.EvalSymlinks(filepath.Dir(value))
	if err != nil {
		return "", nil
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", nil
	}
	path := filepath.Join(parent, filepath.Base(value))
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil
	}
	return path, info
}

func (s *Syncer) applySongRemovals(ctx context.Context, source config.Source, root string, pending []pendingRemoval, opts SyncOptions, outcome *sourceRunOutcome) map[string]bool {
	items := make([]songchange.Item, 0, len(pending))
	byPath := make(map[string]os.FileInfo, len(pending))
	for _, candidate := range pending {
		if _, known := byPath[candidate.item.Path]; known {
			continue
		}
		byPath[candidate.item.Path] = candidate.file
		protected, err := opts.appendOnlyTargets.Contains(candidate.item.Path)
		if protected || err != nil || opts.appendOnlyTargetsErr != nil {
			item := candidate.item
			item.Reason += "; append-only source protection"
			s.reportKeptSong(source.ID, item, outcome)
			continue
		}
		items = append(items, candidate.item)
	}
	decision, err := songchange.Confirm(source.ID, items, opts.ConfirmSongChanges)
	if err != nil {
		s.reportRemovalError(source.ID, err)
	}
	for _, item := range decision.Kept {
		s.reportKeptSong(source.ID, item, outcome)
	}
	removed := make(map[string]bool, len(decision.Approved))
	for _, item := range decision.Approved {
		if ctx.Err() != nil {
			s.reportKeptSong(source.ID, item, outcome)
			continue
		}
		path, current := localSong(root, item.Path)
		before := byPath[item.Path]
		protected, err := opts.appendOnlyTargets.Contains(path)
		if protected || err != nil || path != item.Path || current == nil || !os.SameFile(before, current) ||
			before.Size() != current.Size() || !before.ModTime().Equal(current.ModTime()) {
			item.Reason += "; file changed before removal"
			s.reportKeptSong(source.ID, item, outcome)
			continue
		}
		if err := os.Remove(path); err != nil {
			item.Reason += "; " + err.Error()
			s.reportKeptSong(source.ID, item, outcome)
			continue
		}
		removed[path] = true
		_ = s.Emitter.Emit(output.Event{Timestamp: s.Now(), Level: output.LevelInfo, Event: output.EventSongRemoved,
			SourceID: source.ID, Message: fmt.Sprintf("[%s] removed %q (%s)", source.ID, item.Path, item.Reason)})
	}
	return removed
}

func (s *Syncer) reportKeptSong(sourceID string, item songchange.Item, outcome *sourceRunOutcome) {
	outcome.KeptSongs = append(outcome.KeptSongs, item)
	_ = s.Emitter.Emit(output.Event{Timestamp: s.Now(), Level: output.LevelWarn, Event: output.EventSongKept,
		SourceID: sourceID, Message: fmt.Sprintf("[%s] kept: %s", sourceID, item.String())})
}

func (s *Syncer) reportRemovalError(sourceID string, err error) {
	_ = s.Emitter.Emit(output.Event{Timestamp: s.Now(), Level: output.LevelWarn, Event: output.EventSourcePreflight,
		SourceID: sourceID, Message: fmt.Sprintf("[%s] song removal: %v", sourceID, err)})
}

func (s *Syncer) removeDepartedSoundCloud(ctx context.Context, source config.Source, swap soundCloudStateSwap, opts SyncOptions, outcome *sourceRunOutcome) error {
	state, err := parseSoundCloudSyncState(swap.OriginalSyncPath)
	if err != nil {
		return err
	}
	root, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return err
	}
	remote := make(map[string]bool, len(swap.RemoteTracks))
	for _, track := range swap.RemoteTracks {
		remote[track.ID] = true
	}
	// Entries added by this download were never part of the preflight
	// comparison. They can belong to a track added remotely during the run.
	type stateTrack struct{ id, path string }
	prior := make(map[stateTrack]bool, len(swap.priorEntries))
	for _, entry := range swap.priorEntries {
		prior[stateTrack{entry.ID, entry.FilePath}] = true
	}
	paths := make([]string, len(state.Entries))
	protected := map[string]bool{}
	for i, entry := range state.Entries {
		path, _ := localSong(root, entry.FilePath)
		paths[i] = path
		if path != "" && (remote[entry.ID] || !prior[stateTrack{entry.ID, entry.FilePath}]) {
			protected[path] = true
		}
	}
	var pending []pendingRemoval
	reason := "track left the SoundCloud source"
	if strings.HasSuffix(effectiveSoundCloudListURL(source), "/likes") {
		reason = "track left the SoundCloud likes"
	}
	for i, entry := range state.Entries {
		_, idErr := strconv.ParseUint(entry.ID, 10, 64)
		if idErr != nil || paths[i] == "" || remote[entry.ID] || protected[paths[i]] {
			continue
		}
		path, info := localSong(root, paths[i])
		if path != "" {
			pending = append(pending, pendingRemoval{songchange.Item{Path: path, Reason: reason, Kind: songchange.Remove}, info})
		}
	}
	removed := s.applySongRemovals(ctx, source, root, pending, opts, outcome)
	if len(removed) == 0 {
		return nil
	}
	rows := make(map[string]string, len(removed))
	for i, entry := range state.Entries {
		if removed[paths[i]] {
			rows[entry.RawLine] = ""
		}
	}
	return editSoundCloudStateRows(swap.OriginalSyncPath, rows)
}
