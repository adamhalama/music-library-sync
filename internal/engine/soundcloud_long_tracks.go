package engine

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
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
	args := []string{"--ignore-config", "--no-cache-dir", "--skip-download", "--no-playlist", "--playlist-items", "1",
		"--print", "%(id)s\t%(duration)s\t%(title)s", "--", track.URL}
	var output []byte
	var err error
	if signIn := soundCloudSignInFromContext(ctx); signIn.token != "" {
		output, _, err = signIn.lookup(ctx, track.URL, "%(id)s\t%(duration)s\t%(title)s", "--no-playlist", "--playlist-items", "1")
	} else {
		output, err = exec.CommandContext(ctx, "yt-dlp", args...).Output()
	}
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

func filterLongSoundCloudTracks(ctx context.Context, tracks []soundCloudRemoteTrack, newIDs idSet) ([]soundCloudRemoteTrack, []SoundCloudLongTrack, idSet) {
	skipped, unresolved := probeSoundCloudDurations(ctx, soundCloudDurationCandidates(tracks, newIDs))
	if len(skipped) == 0 {
		return tracks, nil, unresolved
	}
	skippedIDs := idSet{}
	for _, track := range skipped {
		skippedIDs[track.ID] = struct{}{}
	}
	kept := make([]soundCloudRemoteTrack, 0, len(tracks)-len(skipped))
	for _, track := range tracks {
		if _, skip := skippedIDs[track.ID]; !skip {
			kept = append(kept, track)
		}
	}
	return kept, skipped, unresolved
}

func soundCloudDurationCandidates(tracks []soundCloudRemoteTrack, ids idSet) []soundCloudRemoteTrack {
	var candidates []soundCloudRemoteTrack
	seen := idSet{}
	for _, track := range tracks {
		_, selected := ids[track.ID]
		_, duplicate := seen[track.ID]
		if selected && !duplicate {
			candidates = append(candidates, track)
			seen[track.ID] = struct{}{}
		}
	}
	return candidates
}

func probeSoundCloudDurations(ctx context.Context, candidates []soundCloudRemoteTrack) ([]SoundCloudLongTrack, idSet) {
	if len(candidates) == 0 {
		return nil, nil
	}

	matches := make([]SoundCloudLongTrack, len(candidates))
	unknown := make([]bool, len(candidates))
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
				if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
					unknown[i] = true
				} else if duration > SoundCloudMaxTrackSeconds {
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
	unresolved := idSet{}
	for i, match := range matches {
		if unknown[i] {
			unresolved[candidates[i].ID] = struct{}{}
		} else if match.ID != "" {
			skipped = append(skipped, match)
		}
	}
	return skipped, unresolved
}

func (s *Syncer) retrySoundCloudDurations(ctx context.Context, source config.Source, defaults config.Defaults, dir string, tracks []soundCloudRemoteTrack, unresolved idSet, rejectionTitle string) []SoundCloudLongTrack {
	if len(unresolved) == 0 || ctx.Err() != nil {
		return nil
	}
	statePath, err := config.ResolveStateFile(defaults.StateDir, source.StateFile)
	if err != nil {
		return nil
	}
	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		return nil
	}

	archivePath := source.DownloadArchivePath
	if source.DownloadStageDir == "" && !source.AppendOnlyStaging {
		rawArgs, _ := extractYTDLPArgs(source.Adapter.ExtraArgs)
		if customPath, ok := extractDownloadArchiveArg(rawArgs); ok {
			// Outside staging, yt-dlp resolves a custom archive relative to scdl's cwd.
			archivePath, err = config.ExpandPath(customPath)
			if !filepath.IsAbs(archivePath) {
				archivePath = filepath.Join(dir, archivePath)
			}
		}
	}
	if archivePath == "" && err == nil {
		archivePath, err = resolveSoundCloudArchivePath(source, defaults)
	}
	if err != nil {
		return nil
	}
	downloaded, err := parseSoundCloudArchive(archivePath)
	if err != nil {
		return nil
	}
	for id := range state.ByID {
		downloaded[id] = struct{}{}
	}

	// These IDs were absent from both files before planning. An archive entry
	// can survive a graceful break even when scdl never rewrites its sync file.
	candidates := soundCloudDurationCandidates(tracks, unresolved)
	remaining := candidates[:0]
	for _, track := range candidates {
		if _, ok := downloaded[track.ID]; !ok {
			remaining = append(remaining, track)
		}
	}
	skipped, stillUnresolved := probeSoundCloudDurations(ctx, remaining)
	if rejectionTitle != "" && len(remaining) == 1 && ctx.Err() == nil {
		track := remaining[0]
		// The exact filter accepts unknown durations. Its rejection proves the
		// track was too long even when neither lookup reports a duration.
		if _, unknown := stillUnresolved[track.ID]; unknown {
			skipped = append(skipped, SoundCloudLongTrack{
				ID: track.ID, Title: soundCloudTrackDisplayTitle(track, rejectionTitle),
				URL: sanitizeSoundCloudFreeDownloadURL(track.URL),
			})
		}
	}
	for i := range skipped {
		track := &skipped[i]
		track.SourceID = source.ID
		s.emitTrackEvent(source, progress.TrackEvent{
			Kind: progress.TrackSkip, TrackID: track.ID, TrackName: track.Title, Reason: "over 20:00",
		})
		s.emitSoundCloudLongTrack(*track, true)
	}
	return skipped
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

// A combined filter can reject a short track. Only the exact duration
// filter supplies a title that can be used as evidence of a long track.
func soundCloudDurationRejection(output string) (bool, string) {
	matched := false
	for _, line := range strings.Split(output, "\n") {
		title, detail, ok := strings.Cut(strings.TrimSpace(line), " does not pass filter (")
		if !ok {
			continue
		}
		filter, ok := strings.CutSuffix(detail, "), skipping ..")
		if ok && filter == soundCloudDurationFilter {
			return true, strings.TrimPrefix(title, "[download] ")
		}
		matched = matched || (ok && strings.Contains(filter, soundCloudDurationFilter))
	}
	return matched, ""
}
