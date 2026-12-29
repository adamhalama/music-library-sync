package librarysync

import (
	"context"
	"path/filepath"
	"testing"
)

func TestAppendRecordReceiverPaths(t *testing.T) {
	const matching = "soundcloud 123 nested/new song.mp3\n"
	const other = "soundcloud 123 other.mp3\n"
	const oldArchive = "# unchanged\r\nsoundcloud 7\n"
	for _, tc := range []struct {
		name, rows, wantID string
		conflict           bool
	}{
		{"matching only", matching, "123", false},
		{"matching first", matching + other, "", true},
		{"matching last", other + matching, "", true},
		{"other only", other, "", true},
		{"pathless only", "soundcloud 123\n", "", true},
		{"directory suffix", matching + "soundcloud 123 nested/new song.mp3/\n", "", true},
		{"dot suffix", matching + "soundcloud 123 nested/new song.mp3/.\n", "", true},
	} {
		for _, side := range []string{"peer", "local"} {
			t.Run(side+"/"+tc.name, func(t *testing.T) {
				local, peer := recordPair(t)
				sender, receiver := local, peer
				if side == "local" {
					sender, receiver = peer, local
				}
				putFile(t, sender.LibrarySync.Root, trackName, "music")
				putFile(t, sender.Defaults.StateDir, sender.Sources[0].StateFile, matching)
				received := filepath.Join(receiver.LibrarySync.Root, trackName)
				state, archive := recordPaths(receiver)
				putFile(t, receiver.Defaults.StateDir, filepath.Base(state), tc.rows)
				putFile(t, receiver.Defaults.StateDir, filepath.Base(archive), oldArchive)
				library := fixtureLibrary(t, local)

				dry, err := library.SyncAppendOnly(context.Background(), "archive", true)
				if tc.conflict {
					if err != nil || dry.WouldCopy != 0 || dry.RecordConflicts != 1 || len(dry.Items) != 1 || dry.Items[0].Outcome != outcomeRecordConflict || dry.Items[0].Error == "" {
						t.Fatalf("dry run conflict %+v: %v", dry, err)
					}
					assertMissing(t, received)
					assertMissing(t, state+".lock")
					if readFile(t, state) != tc.rows || readFile(t, archive) != oldArchive {
						t.Fatal("dry run changed receiver records")
					}
					report, err := library.SyncAppendOnly(context.Background(), "archive", false)
					if err != nil || report.Copied != 0 || report.RecordConflicts != 1 || len(report.Items) != 1 || report.Items[0].Outcome != outcomeRecordConflict {
						t.Fatalf("copy conflict %+v: %v", report, err)
					}
					assertMissing(t, received)
					if readFile(t, state) != tc.rows || readFile(t, archive) != oldArchive {
						t.Fatal("conflict changed receiver records")
					}
					return
				}

				if err != nil || dry.WouldCopy != 1 || len(dry.Items) != 1 {
					t.Fatalf("dry run %+v: %v", dry, err)
				}
				preview := dry.Items[0]
				if preview.Receiver != side || preview.WouldRecordID != tc.wantID || preview.RecordedID != "" || dry.Unrecorded != 0 || preview.IDNotRecorded != "" {
					t.Errorf("unexpected recording preview: %+v", dry)
				}
				assertMissing(t, received)
				assertMissing(t, state+".lock")
				if readFile(t, state) != tc.rows || readFile(t, archive) != oldArchive {
					t.Fatal("dry run changed receiver records")
				}

				report, err := library.SyncAppendOnly(context.Background(), "archive", false)
				if err != nil || report.Copied != 1 || len(report.Items) != 1 || readFile(t, received) != "music" {
					t.Fatalf("copy %+v: %v", report, err)
				}
				item := report.Items[0]
				if item.Receiver != side || item.RecordedID != tc.wantID || report.Unrecorded != 0 || item.IDNotRecorded != "" {
					t.Errorf("unexpected recording result: %+v", report)
				}
				wantArchive := oldArchive + "soundcloud 123\n"
				if a, b := readFile(t, state), readFile(t, archive); a != tc.rows || b != wantArchive {
					t.Errorf("receiver state %q, archive %q", a, b)
				}
			})
		}
	}
}
