package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSpotifySyncState(t *testing.T) {
	tmp := t.TempDir()
	statePath := filepath.Join(tmp, "spotify.sync")
	payload := `# udl spotify state v2
1abc234def
 spotify 2abc234def
 https://open.spotify.com/track/3abc234def?si=redacted
4abc234def	title=Regent+-+Permean	path=Regent%2FPermean.mp3
bad-line
`
	if err := os.WriteFile(statePath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write state file: %v", err)
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state file: %v", err)
	}
	if len(state.KnownIDs) != 4 {
		t.Fatalf("expected 4 known ids, got %d", len(state.KnownIDs))
	}
	entry, ok := state.Entries["4abc234def"]
	if !ok {
		t.Fatalf("expected metadata entry for id 4abc234def")
	}
	if entry.DisplayName != "Regent - Permean" {
		t.Fatalf("unexpected parsed display name: %q", entry.DisplayName)
	}
	if entry.LocalPath != "Regent/Permean.mp3" {
		t.Fatalf("unexpected parsed local path: %q", entry.LocalPath)
	}
}

func TestAppendSpotifySyncStateID(t *testing.T) {
	tmp := t.TempDir()
	statePath := filepath.Join(tmp, "spotify.sync")

	if err := appendSpotifySyncStateID(statePath, "1abc234def"); err != nil {
		t.Fatalf("append id: %v", err)
	}
	if err := appendSpotifySyncStateID(statePath, "https://open.spotify.com/track/2abc234def"); err != nil {
		t.Fatalf("append id from url: %v", err)
	}

	payload, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	text := string(payload)
	if text == "" {
		t.Fatalf("expected state content")
	}
	if text[0] != '#' {
		t.Fatalf("expected state file header, got %q", text)
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if len(state.KnownIDs) != 2 {
		t.Fatalf("expected 2 known ids, got %d", len(state.KnownIDs))
	}
}

func TestUpsertSpotifySyncStateEntry(t *testing.T) {
	tmp := t.TempDir()
	statePath := filepath.Join(tmp, "spotify.sync")

	if err := upsertSpotifySyncStateEntry(statePath, "41gXFhitx4whS6PsoXREzy", "Regent - Permean", "spotify/Regent - Permean.mp3"); err != nil {
		t.Fatalf("append entry: %v", err)
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.KnownIDs["41gXFhitx4whS6PsoXREzy"]; !ok {
		t.Fatalf("expected known id entry")
	}
	entry, ok := state.Entries["41gXFhitx4whS6PsoXREzy"]
	if !ok {
		t.Fatalf("expected metadata entry")
	}
	if entry.DisplayName != "Regent - Permean" {
		t.Fatalf("unexpected display name %q", entry.DisplayName)
	}
	if entry.LocalPath != "spotify/Regent - Permean.mp3" {
		t.Fatalf("unexpected local path %q", entry.LocalPath)
	}
}

func TestUpsertSpotifySyncStateEntryReplacesExistingID(t *testing.T) {
	tmp := t.TempDir()
	statePath := filepath.Join(tmp, "spotify.sync")
	trackID := "41gXFhitx4whS6PsoXREzy"
	payload := "# udl spotify state v2\n" +
		trackID + "\ttitle=Regent+-+Permean\tpath=old.mp3\n" +
		trackID + "\ttitle=duplicate\tpath=duplicate.mp3\n"
	if err := os.WriteFile(statePath, []byte(payload), 0o640); err != nil {
		t.Fatalf("write state: %v", err)
	}

	if err := upsertSpotifySyncStateEntry(statePath, trackID, "", "new.mp3"); err != nil {
		t.Fatalf("upsert entry: %v", err)
	}

	updated, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if got := strings.Count(string(updated), trackID); got != 1 {
		t.Fatalf("expected one state row for track, got %d in %q", got, updated)
	}
	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	entry := state.Entries[trackID]
	if entry.DisplayName != "Regent - Permean" {
		t.Fatalf("expected existing title to be preserved, got %q", entry.DisplayName)
	}
	if entry.LocalPath != "new.mp3" {
		t.Fatalf("expected path to be replaced, got %q", entry.LocalPath)
	}
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat state: %v", err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("expected mode 0640 to be preserved, got %o", info.Mode().Perm())
	}
}

func TestParseSpotifySyncStateReadsSpotDLJSON(t *testing.T) {
	tmp := t.TempDir()
	statePath := filepath.Join(tmp, "spotify.sync.spotdl")
	payload := `{
  "type": "sync",
  "songs": [
    {
      "song_id": "2GcncPaqXotQIPokzRM5pP",
      "name": "90s Bitch",
      "artist": "Maddix, The Rocketman"
    }
  ]
}`
	if err := os.WriteFile(statePath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write state file: %v", err)
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state file: %v", err)
	}
	if _, ok := state.KnownIDs["2GcncPaqXotQIPokzRM5pP"]; !ok {
		t.Fatalf("expected spotDL song_id to be known, got %+v", state.KnownIDs)
	}
	if got := state.Entries["2GcncPaqXotQIPokzRM5pP"].DisplayName; got != "Maddix, The Rocketman - 90s Bitch" {
		t.Fatalf("unexpected display name %q", got)
	}
}

func TestParseSpotifySyncStateReadsHybridSpotDLAndUDLTrailingLines(t *testing.T) {
	tmp := t.TempDir()
	statePath := filepath.Join(tmp, "spotify.sync.spotdl")
	payload := `{"songs":[{"song_id":"2GcncPaqXotQIPokzRM5pP","name":"90s Bitch","artist":"Maddix"}]}` +
		`4Q6TuhtBOgaV0m8mlccIpU	title=Dance+With+The+Devil`
	if err := os.WriteFile(statePath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write state file: %v", err)
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state file: %v", err)
	}
	if _, ok := state.KnownIDs["2GcncPaqXotQIPokzRM5pP"]; !ok {
		t.Fatalf("expected JSON id to be known")
	}
	if _, ok := state.KnownIDs["4Q6TuhtBOgaV0m8mlccIpU"]; !ok {
		t.Fatalf("expected trailing UDL id to be known, got %+v", state.KnownIDs)
	}
}

func TestLoadSpotifySyncStateUsesSiblingWritePathForSpotDLState(t *testing.T) {
	tmp := t.TempDir()
	legacyPath := filepath.Join(tmp, "technicko.sync.spotdl")
	udlPath := filepath.Join(tmp, "technicko.sync.spotify")
	if err := os.WriteFile(legacyPath, []byte(`{"songs":[{"song_id":"2GcncPaqXotQIPokzRM5pP","name":"90s Bitch","artist":"Maddix"}]}`), 0o644); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	if err := os.WriteFile(udlPath, []byte("4Q6TuhtBOgaV0m8mlccIpU\ttitle=Reinier+-+Dance\n"), 0o644); err != nil {
		t.Fatalf("write udl state: %v", err)
	}

	state, store, err := loadSpotifySyncState(legacyPath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if store.ReadPath != legacyPath || store.WritePath != udlPath {
		t.Fatalf("unexpected state store: %+v", store)
	}
	if _, ok := state.KnownIDs["2GcncPaqXotQIPokzRM5pP"]; !ok {
		t.Fatalf("expected legacy id to be merged")
	}
	if _, ok := state.KnownIDs["4Q6TuhtBOgaV0m8mlccIpU"]; !ok {
		t.Fatalf("expected sibling udl id to be merged")
	}
}

func TestSpotifyBackfillMatchesSequentialCheckpoints(t *testing.T) {
	entries := []spotifyStateBackfillEntry{
		{ID: "1abc234def", DisplayName: " New + name "},
		{ID: "https://open.spotify.com/track/1abc234def", DisplayName: "ignored"},
		{ID: "2abc234def", LocalPath: "sub/Song 2.mp3"},
		{ID: "3abc234def", DisplayName: "Three"},
		{ID: "4abc234def"}, {ID: ""},
	}
	for name, initial := range map[string]string{
		"empty":      "",
		"comments":   "# existing\r\n4abc234def\n\n# tail",
		"duplicates": "1abc234def\tpath=original.mp3\n# keep\n1abc234def\n2abc234def\ttitle=Two\n\n",
		"mixed":      " { \"songs\": [] }\n# comment\n2abc234def\ttitle=Two\n",
		"json":       `{"songs":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path, ref := filepath.Join(dir, "batch"), filepath.Join(dir, "reference")
			for _, file := range []string{path, ref} {
				if err := os.WriteFile(file, []byte(initial), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, i := range []int{0, 2, 3} {
				e := entries[i]
				if err := upsertSpotifySyncStateEntry(ref, e.ID, e.DisplayName, e.LocalPath); err != nil {
					t.Fatal(err)
				}
			}
			state := spotifySyncState{KnownIDs: map[string]struct{}{"4abc234def": {}}}
			if n, err := appendSpotifyStateBackfillEntries(path, entries, &state); err != nil || n != 3 {
				t.Fatal(n, err)
			}
			if state.Entries["1abc234def"].DisplayName != "New + name" || len(state.KnownIDs) != 4 {
				t.Fatal(state)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(ref)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("got %q, want %q", got, want)
			}
			before, err := os.Stat(path)
			if err != nil || before.Mode().Perm() != 0600 {
				t.Fatal(before, err)
			}
			if n, err := appendSpotifyStateBackfillEntries(path, entries, &state); err != nil || n != 0 {
				t.Fatal(n, err)
			}
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Fatal("retry replaced state", err)
			}
		})
	}
}

func TestSpotifyBackfillPermissionFailureAndRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	if err := os.WriteFile(path, []byte("# original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	entries := []spotifyStateBackfillEntry{{ID: "1abc234def"}, {ID: "2abc234def"}}
	var state spotifySyncState
	n, err := appendSpotifyStateBackfillEntries(path, entries, &state)
	if err == nil {
		t.Skip("directory permissions not enforced")
	}
	if !os.IsPermission(err) || n != 0 || state.KnownIDs != nil || state.Entries != nil {
		t.Fatal(n, err, state)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "# original\n" {
		t.Fatal(string(data), err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if n, err := appendSpotifyStateBackfillEntries(path, entries, &state); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}

func TestSpotifyStateInterruptedReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	// A directory at the destination forces rename to fail after the temp file closes.
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeSpotifyStateAtomically(path, []byte("partial"), 0600); err == nil {
		t.Fatal("unexpected replacement")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 || !files[0].IsDir() {
		t.Fatal(files, err)
	}
}
