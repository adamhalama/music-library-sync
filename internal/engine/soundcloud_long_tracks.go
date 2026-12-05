package engine

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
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

func soundCloudDurationFilterMatched(output string) bool {
	filter := fmt.Sprintf("duration<=?%d", SoundCloudMaxTrackSeconds)
	for _, line := range strings.Split(output, "\n") {
		_, detail, ok := strings.Cut(line, " does not pass filter (")
		if ok && strings.HasSuffix(strings.TrimSpace(detail), "), skipping ..") && strings.Contains(detail, filter) {
			return true
		}
	}
	return false
}
