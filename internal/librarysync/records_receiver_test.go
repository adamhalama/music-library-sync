package librarysync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/fileops"
)

func TestRecordAppendOnlyReceiverSameIDRows(t *testing.T) {
	const (
		oldState   = "# untouched\r\nsoundcloud 7 old.mp3\n"
		oldArchive = "# untouched\r\nsoundcloud 7\n"
		matching   = "soundcloud 123 nested/new song.mp3\n"
		other      = "soundcloud 123 other.mp3\n"
		pathless   = "soundcloud 123\n"
	)

	t.Run("equivalent relative and absolute paths", func(t *testing.T) {
		cfg, _ := libraryFixture(t)
		file := putFile(t, cfg.LibrarySync.Root, trackName, "music")
		resolved, err := fileops.ResolveSymlinks(file)
		if err != nil {
			t.Fatal(err)
		}
		state, archive := recordPaths(cfg)
		before := oldState + matching + "soundcloud 123 " + resolved + "\n"
		putFile(t, cfg.Defaults.StateDir, filepath.Base(state), before)
		putFile(t, cfg.Defaults.StateDir, filepath.Base(archive), oldArchive)
		for range 2 {
			got := RecordAppendOnly(cfg, "archive", []RecordEntry{trackEntry()})
			if len(got) != 1 || got[0].RecordedID != "123" || got[0].IDNotRecorded != "" {
				t.Fatalf("unexpected result: %+v", got)
			}
			if readFile(t, state) != before || readFile(t, archive) != oldArchive+"soundcloud 123\n" {
				t.Fatal("expected only one archive append")
			}
		}
	})

	outside := "soundcloud 123 " + filepath.Join(t.TempDir(), "outside.mp3") + "\n"
	for _, tc := range []struct {
		name, rows, archive string
	}{
		{"match then conflict", matching + other, ""},
		{"conflict then match", other + matching, oldArchive + "soundcloud 123\n"},
		{"outside library", matching + outside, oldArchive},
		{"pathless row", pathless + matching, oldArchive},
		{"parent traversal", matching + "soundcloud 123 missing/../nested/new song.mp3\n", oldArchive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := libraryFixture(t)
			putFile(t, cfg.LibrarySync.Root, trackName, "music")
			state, archive := recordPaths(cfg)
			putFile(t, cfg.Defaults.StateDir, filepath.Base(state), oldState+tc.rows)
			if tc.archive != "" {
				putFile(t, cfg.Defaults.StateDir, filepath.Base(archive), tc.archive)
			}
			got := RecordAppendOnly(cfg, "archive", []RecordEntry{trackEntry()})
			if len(got) != 1 || got[0].RecordedID != "" || !strings.Contains(got[0].IDNotRecorded, "conflict") {
				t.Fatalf("unexpected result: %+v", got)
			}
			if readFile(t, state) != oldState+tc.rows {
				t.Fatal("state changed")
			}
			if tc.archive == "" {
				assertMissing(t, archive)
			} else if readFile(t, archive) != tc.archive {
				t.Fatal("archive changed")
			}
		})
	}
}

func TestReceiverPreviewRequiresExistingParentSpelling(t *testing.T) {
	cfg, _ := libraryFixture(t)
	putFile(t, cfg.LibrarySync.Root, "archive/Nested/old.mp3", "old")
	_, err := os.Stat(filepath.Join(cfg.LibrarySync.Root, "archive/nested"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	got := PreviewAppendOnly(cfg, "archive", []RecordEntry{trackEntry()})[0]
	if err == nil {
		if got.WouldRecordID != "" || got.IDNotRecorded == "" {
			t.Fatalf("mismatched parent spelling: %+v", got)
		}
	} else if got.WouldRecordID != "123" || got.IDNotRecorded != "" {
		t.Fatalf("missing parent: %+v", got)
	}
}

func TestReceiverRefusesTwoIDsForOneBatchPath(t *testing.T) {
	cfg, _ := libraryFixture(t)
	putFile(t, cfg.LibrarySync.Root, trackName, "music")
	entries := []RecordEntry{trackEntry(), trackEntry()}
	entries[1].ProviderID = "456"
	for _, dry := range []bool{true, false} {
		results, err := recordAppendOnly(context.Background(), cfg, "archive", entries, dry)
		if err != nil {
			t.Fatalf("dry=%t: unexpected err %v", dry, err)
		}
		for _, got := range results {
			if got.RecordedID != "" || got.WouldRecordID != "" || got.IDNotRecorded == "" {
				t.Errorf("dry=%t: %+v", dry, got)
			}
		}
	}
	state, archive := recordPaths(cfg)
	assertMissing(t, state)
	assertMissing(t, archive)
}
