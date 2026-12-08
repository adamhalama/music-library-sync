package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine/progress"
	"github.com/jaa/update-downloads/internal/output"
)

const SoundCloudMaxTrackSeconds = 1200

const soundCloudDurationWorkers = 4

type SoundCloudLongTrack struct {
	SourceID string  `json:"source_id"`
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	URL      string  `json:"url"`
	Duration float64 `json:"duration_seconds"`
}

var lookupSoundCloudTrackDurationFn = lookupSoundCloudTrackDuration

func lookupSoundCloudTrackDuration(ctx context.Context, track soundCloudRemoteTrack) (float64, string) {
	if track.URL == "" || track.URL == "NA" {
		return 0, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"--ignore-config", "--skip-download", "--no-playlist", "--playlist-items", "1",
		"--print", "%(id)s\t%(duration)s\t%(title)s", "--", track.URL}
	output, err := exec.CommandContext(ctx, "yt-dlp", args...).Output()
	if err != nil {
		return 0, ""
	}
	id, rest, _ := strings.Cut(string(output), "\t")
	value, title, _ := strings.Cut(rest, "\t")
	if id != track.ID {
		return 0, ""
	}
	duration, _ := strconv.ParseFloat(value, 64)
	return duration, strings.TrimSpace(title)
}

func filterLongSoundCloudTracks(ctx context.Context, tracks []soundCloudRemoteTrack, newIDs idSet) ([]soundCloudRemoteTrack, []SoundCloudLongTrack) {
	var candidates []soundCloudRemoteTrack
	seen := idSet{}
	for _, track := range tracks {
		_, isNew := newIDs[track.ID]
		_, duplicate := seen[track.ID]
		if isNew && !duplicate {
			candidates = append(candidates, track)
			seen[track.ID] = struct{}{}
		}
	}
	if len(candidates) == 0 {
		return tracks, nil
	}

	matches := make([]SoundCloudLongTrack, len(candidates))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for n := 0; n < min(soundCloudDurationWorkers, len(candidates)); n++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				track := candidates[i]
				duration, title := lookupSoundCloudTrackDurationFn(ctx, track)
				if duration > SoundCloudMaxTrackSeconds && !math.IsInf(duration, 0) {
					matches[i] = SoundCloudLongTrack{
						ID: track.ID, Title: soundCloudTrackDisplayTitle(track, title),
						URL: sanitizeSoundCloudFreeDownloadURL(track.URL), Duration: duration,
					}
				}
			}
		}()
	}
sendJobs:
	for i := range candidates {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break sendJobs
		}
	}
	close(jobs)
	workers.Wait()

	var skipped []SoundCloudLongTrack
	skippedIDs := idSet{}
	for _, match := range matches {
		if match.ID != "" {
			skipped = append(skipped, match)
			skippedIDs[match.ID] = struct{}{}
		}
	}
	if len(skipped) == 0 {
		return tracks, nil
	}
	kept := make([]soundCloudRemoteTrack, 0, len(tracks)-len(skipped))
	for _, track := range tracks {
		if _, skip := skippedIDs[track.ID]; !skip {
			kept = append(kept, track)
		}
	}
	return kept, skipped
}

func soundCloudTrackDisplayTitle(track soundCloudRemoteTrack, lookupTitle string) string {
	for _, title := range []string{track.Title, lookupTitle} {
		if title = strings.TrimSpace(title); title != "" && !strings.EqualFold(title, "NA") {
			return title
		}
	}
	return track.ID
}

func (track SoundCloudLongTrack) String() string {
	if track.Duration == 0 {
		return fmt.Sprintf("[%s] %s (over 20:00) %s", track.SourceID, track.Title, track.URL)
	}
	seconds := int(track.Duration)
	displayDuration := fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
	if seconds >= 3600 {
		displayDuration = fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("[%s] %s (%s) %s", track.SourceID, track.Title, displayDuration, track.URL)
}

func (result SyncResult) LongTrackSummaryLines() []string {
	if len(result.SkippedLongTracks) == 0 {
		return nil
	}
	lines := []string{fmt.Sprintf("Skipped %d SoundCloud track(s) over 20 minutes", len(result.SkippedLongTracks))}
	for _, track := range result.SkippedLongTracks {
		lines = append(lines, track.String())
	}
	return lines
}

func (s *Syncer) emitSoundCloudLongTrack(track SoundCloudLongTrack, duringDownload bool) {
	_ = s.Emitter.Emit(output.Event{
		Timestamp: s.Now(), Level: output.LevelInfo, Event: output.EventSoundCloudLongTrack,
		SourceID: track.SourceID, Message: "[skip] " + track.String(),
		Details: map[string]any{"track": track, "during_download": duringDownload},
	})
}

var soundCloudDurationFilter = fmt.Sprintf("duration<=?%d", SoundCloudMaxTrackSeconds)

const soundCloudFilterMetadataPrefix = "[info] udl SoundCloud track "

const SoundCloudFilterMetadataTemplate = "pre_process:" + soundCloudFilterMetadataPrefix +
	"%(playlist_autonumber|0)s\t%(id)s\t%(duration|0)s\t%(title)j"

type soundCloudItem struct {
	Index int
	Title string
}

type soundCloudFilterMetadata struct {
	ID       string
	Duration float64
}

type soundCloudDurationRejection struct {
	Item   soundCloudItem
	Filter string
}

func soundCloudFilterRejection(line string) (title, filter string) {
	title, detail, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "[download] "), " does not pass filter (")
	if !ok {
		return "", ""
	}
	filter, ok = strings.CutSuffix(detail, "), skipping ..")
	if !ok {
		return "", ""
	}
	return title, filter
}

func soundCloudDurationFilterMatched(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		_, filter := soundCloudFilterRejection(line)
		if strings.Contains(filter, soundCloudDurationFilter) {
			return true
		}
	}
	return false
}

func parseSoundCloudFilterMetadata(line string) (soundCloudItem, soundCloudFilterMetadata, bool) {
	payload, ok := strings.CutPrefix(strings.TrimSpace(line), soundCloudFilterMetadataPrefix)
	if !ok {
		return soundCloudItem{}, soundCloudFilterMetadata{}, false
	}
	parts := strings.SplitN(payload, "\t", 4)
	if len(parts) != 4 {
		return soundCloudItem{}, soundCloudFilterMetadata{}, false
	}
	index, _ := strconv.Atoi(parts[0])
	duration, _ := strconv.ParseFloat(parts[2], 64)
	var title string
	if err := json.Unmarshal([]byte(parts[3]), &title); err != nil {
		return soundCloudItem{}, soundCloudFilterMetadata{}, false
	}
	return soundCloudItem{Index: index, Title: title}, soundCloudFilterMetadata{ID: parts[1], Duration: duration}, true
}

func (s *Syncer) reportSoundCloudDurationRejections(source, sourceForExec config.Source, tracks []soundCloudRemoteTrack, rejections []soundCloudDurationRejection, metadata map[soundCloudItem]soundCloudFilterMetadata) []SoundCloudLongTrack {
	var skipped []SoundCloudLongTrack
	seen := idSet{}
	for _, rejection := range rejections {
		item := rejection.Item
		meta, found := metadata[item]
		if found {
			if !(meta.Duration > SoundCloudMaxTrackSeconds) || math.IsInf(meta.Duration, 0) {
				continue
			}
		} else if rejection.Filter != soundCloudDurationFilter {
			// A combined filter can reject a short track or one with no duration.
			continue
		}

		track := soundCloudRejectedTrack(source, sourceForExec, tracks, item, meta.ID)
		s.emitTrackEvent(source, progress.TrackEvent{
			Kind: progress.TrackSkip, Index: item.Index, TrackName: item.Title, Reason: "over 20:00", TrackID: track.ID,
		})
		if track.URL == "" || track.URL == "NA" || item.Title == "" {
			continue
		}
		if _, duplicate := seen[track.ID]; duplicate {
			continue
		}
		seen[track.ID] = struct{}{}
		skip := SoundCloudLongTrack{
			SourceID: source.ID, ID: track.ID, Title: item.Title,
			URL: sanitizeSoundCloudFreeDownloadURL(track.URL), Duration: meta.Duration,
		}
		skipped = append(skipped, skip)
		s.emitSoundCloudLongTrack(skip, true)
	}
	return skipped
}

func soundCloudRejectedTrack(source, sourceForExec config.Source, tracks []soundCloudRemoteTrack, item soundCloudItem, id string) soundCloudRemoteTrack {
	if id != "" {
		for _, track := range tracks {
			if track.ID == id {
				return track
			}
		}
		return soundCloudRemoteTrack{}
	}
	if len(tracks) == 1 && (source.Sync.AppendOnly || len(sourceForExec.SelectedPlaylistIDs) != 0) {
		return tracks[0]
	}
	if len(sourceForExec.SelectedPlaylistIDs) != 0 && item.Index > 0 && item.Index <= len(tracks) {
		return tracks[item.Index-1]
	}
	for _, track := range tracks {
		title := strings.TrimSpace(track.Title)
		if title == item.Title || (item.Index > 0 && track.playlistIndex == item.Index && (title == "" || title == "NA")) {
			return track
		}
	}
	return soundCloudRemoteTrack{}
}
