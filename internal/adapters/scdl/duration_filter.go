package scdl

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/jaa/update-downloads/internal/engine"
)

// Keep quoted filter expressions intact when adding a condition to them.
var ytdlpArgument = regexp.MustCompile(`(?:[^\s'"\\]+|'[^']*'|"(?:[^"\\]|\\.)*"|\\.)+`)

func ensureSoundCloudDurationFilter(args string, skipPlaylists bool) string {
	filter := fmt.Sprintf("duration<=?%d", engine.SoundCloudMaxTrackSeconds)
	condition := quoteYTDLPArg(" & " + filter)
	var filterEnds []int
	words := ytdlpArgument.FindAllStringIndex(args, -1)
	for i, word := range words {
		option, value, inline := strings.Cut(args[word[0]:word[1]], "=")
		switch option {
		case "--no-match-filter", "--no-match-filters":
			filterEnds = nil
		case "--match-filter", "--match-filters":
			end := word[1]
			if !inline && i+1 < len(words) {
				next := words[i+1]
				value = args[next[0]:next[1]]
				end = next[1]
			}
			if value != "" && strings.Trim(value, `'"`) != "-" {
				filterEnds = append(filterEnds, end)
			}
		}
	}
	if len(filterEnds) == 0 {
		if skipPlaylists {
			filter = "!playlist_uploader & " + filter
		}
		return "--no-match-filters " + args + " --match-filter '" + filter + "'"
	}
	// yt-dlp ORs separate filters. Add the limit to each active expression.
	for i := len(filterEnds) - 1; i >= 0; i-- {
		end := filterEnds[i]
		args = args[:end] + condition + args[end:]
	}
	return "--no-match-filters " + args
}
