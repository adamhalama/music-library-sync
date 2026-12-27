// Command offline builds a udl-recent-likes executable with a local HTTP
// transport, simulated scdl, synthetic profile, history, library and audio file.
//
//	go run ./internal/recentlikes/testdata/offline /absolute/new-directory
//
// Run it from the repository. It needs Go and ffmpeg.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type object = map[string]any

func main() {
	if len(os.Args) != 2 || !filepath.IsAbs(os.Args[1]) {
		fmt.Fprintln(os.Stderr, "usage: offline <absolute new directory>")
		os.Exit(2)
	}
	if err := generate(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "offline:", err)
		os.Exit(1)
	}
}

// Simulate the scdl probes and the completion log for eligible tracks.
// The offline worker always runs this fixture, even if a real scdl is installed.
const simulatedSCDL = `#!/bin/sh
set -eu
dir=${0%/*}
case "$1" in
  --version) cat "$dir/scdl-version"; exit ;;
  -h) echo "--yt-dlp-args"; exit ;;
  -l) ;;
  *) exit 2 ;;
esac
case "$2" in
  https://api.soundcloud.com/tracks/[1-9]*)
    id=${2##*/}
    case "$id" in *[!0-9]*) exit 2 ;; esac
    ;;
  *) exit 2 ;;
esac
case "$id" in
  900009|900007) ;;
  *) [ -f "$dir/track-$id.wav" ] || exit 2 ;;
esac
if [ -f "$dir/track-$id.wav" ]; then
  cp "$dir/track-$id.wav" "$id.wav"
else
  cp "$dir/original.wav" "$id.wav"
fi
printf '"%s"\t"%s"\n' "$id" "$PWD/$id.wav" >> .udl-scdl-completed
`

func generate(root string) error {
	if err := os.Mkdir(root, 0o700); err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	dir := func(name string) string { return filepath.Join(root, name) }
	for _, name := range []string{"bin", "build", "provider", "state", "library", "holding", "holding-scdl", "holding-batch"} {
		if err := os.Mkdir(dir(name), 0o700); err != nil {
			return err
		}
	}
	if err := build(dir("bin/udl-recent-likes"), dir("build"), dir("provider")); err != nil {
		return err
	}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=4", dir("provider/original.wav")).CombinedOutput(); err != nil {
		return fmt.Errorf("generate audio: %w: %s", err, out)
	}

	if err := os.WriteFile(dir("provider/scdl"), []byte(simulatedSCDL), 0o700); err != nil {
		return err
	}

	const profile = "https://soundcloud.com/example-listener"
	const api = "https://api-v2.soundcloud.com"
	at := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	track := func(id int, title string, durationMs int, downloadable bool) object {
		return object{"kind": "track", "id": id, "title": title, "duration": durationMs, "full_duration": durationMs - 47,
			"permalink_url": fmt.Sprintf("https://soundcloud.com/example-artist/track-%d", id), "downloadable": downloadable,
			"has_downloads_left": downloadable, "policy": "ALLOW", "sharing": "public", "state": "finished", "streamable": true,
			"user": object{"id": 77, "username": "Example Artist"}}
	}
	selected := track(900007, "Synthetic Tone", 4000, true)
	streamed := track(900009, "Stream Only", 4000, false)
	var likes []object
	add := func(kind string, value object) {
		likes = append(likes, object{"kind": "like", "created_at": at.Format(time.RFC3339), kind: value})
		at = at.Add(-time.Hour)
	}
	add("track", streamed)
	add("playlist", object{"kind": "playlist", "id": 5001})
	add("track", track(900008, "Already Downloaded", 200000, true))
	add("track", selected)
	add("track", track(900006, "Long Mix", 3600000, true))
	add("track", track(900005, "Cutoff", 200000, true))
	add("track", track(900004, "Older", 200000, true))

	config := func(holding string) object {
		return object{"version": 1, "profileUrl": profile, "userId": "4242", "cutoffTrackId": "900005", "holdingDir": dir(holding),
			"history": object{"stateFile": dir("state/soundcloud-likes.scdl"), "archiveFile": "", "verifiedRecord": false,
				"approvalFiles": []string{}, "libraryRoots": []string{dir("library")}}}
	}
	scdl := config("holding-scdl")
	scdl["transferMode"] = "scdl"
	batch := config("holding-batch")
	batch["transferMode"] = "scdl"
	batch["batch"] = true
	batch["history"].(object)["archiveFile"] = dir("state/archive.txt")
	routes := object{
		"https://soundcloud.com/discover":                                                 "discover.html",
		api + "/resolve?url=https%3A%2F%2Fsoundcloud.com%2Fexample-listener":              "profile.json",
		api + "/users/4242/likes?limit=100&linked_partitioning=1&offset=0":                "likes.json",
		api + "/resolve?url=https%3A%2F%2Fsoundcloud.com%2Fexample-artist%2Ftrack-900007": "track.json",
		api + "/resolve?url=https%3A%2F%2Fsoundcloud.com%2Fexample-artist%2Ftrack-900009": "streamed.json",
		api + "/tracks/900007/download":                                                   "download.json",
		"https://cf-media.sndcdn.com/original.wav":                                        "original.wav",
	}
	for name, value := range map[string]any{
		"config.json":            config("holding"),
		"config-scdl.json":       scdl,
		"config-batch.json":      batch,
		"provider/routes.json":   routes,
		"provider/profile.json":  object{"kind": "user", "id": 4242, "permalink_url": profile},
		"provider/likes.json":    object{"collection": likes, "next_href": api + "/users/4242/likes?offset=next"},
		"provider/track.json":    selected,
		"provider/streamed.json": streamed,
		"provider/download.json": object{"redirectUri": "https://cf-media.sndcdn.com/original.wav"},
	} {
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(dir(name), data, 0o600); err != nil {
			return err
		}
	}
	for name, text := range map[string]string{
		"provider/scdl-version":       "3.0.9\n",
		"provider/discover.html":      `<script>window.__sc_hydration = [{"hydratable":"apiClient","data":{"id":"synthetic"}}];</script>`,
		"state/soundcloud-likes.scdl": "soundcloud 900008 Already Downloaded.mp3\n",
		"state/archive.txt":           "soundcloud 900008\n",
		"library/Another Song.mp3":    "synthetic",
	} {
		if err := os.WriteFile(dir(name), []byte(text), 0o600); err != nil {
			return err
		}
	}
	fmt.Printf("executable %s\nconfig     %s\nscdl mode  %s\nbatch mode %s\nsaved to   %s\nrequests   %s\n", dir("bin/udl-recent-likes"), dir("config.json"), dir("config-scdl.json"), dir("config-batch.json"), dir("holding"), dir("provider/requests.log"))
	return nil
}

func build(executable, work, provider string) error {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	module := filepath.Dir(strings.TrimSpace(string(out)))
	if err != nil || module == "." {
		return errors.New("run this command from the repository")
	}
	source := filepath.Join(module, "internal", "recentlikes")
	code, err := os.ReadFile(filepath.Join(source, "testdata", "offline", "transport.go.txt"))
	if err != nil {
		return err
	}
	replacement, overlay := filepath.Join(work, "transport.go"), filepath.Join(work, "overlay.json")
	code = fmt.Appendf(code, "\nconst offlineDir = %q\n", provider)
	data, err := json.Marshal(object{"Replace": object{filepath.Join(source, "transport.go"): replacement}})
	if err != nil {
		return err
	}
	if err := errors.Join(os.WriteFile(replacement, code, 0o600), os.WriteFile(overlay, data, 0o600)); err != nil {
		return err
	}
	cmd := exec.Command("go", "build", "-overlay", overlay, "-o", executable, "./cmd/udl-recent-likes")
	cmd.Dir = module
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build: %w: %s", err, out)
	}
	return nil
}
