package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/sourceimport"
)

const (
	likesTestURL     = "https://soundcloud.com/listener/likes"
	likesTestLibrary = "/srv/library"
)

// likesLab runs the real bridge client and helper against a JSON library. No
// Rekordbox library, account or network is involved.
type likesLab struct {
	*testing.T
	root, music, state, db string
	clock                  time.Time
	files                  map[string]engine.VerifiedMedia
	feed                   []string // current worker order, newest first
	use                    RekordboxLikesImportUseCase
	cfg                    config.Config
	backups                int
}

func newLikesLab(t *testing.T) *likesLab {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stub, err := filepath.Abs("testdata/fakerekordbox")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	lab := &likesLab{T: t, root: root, music: filepath.Join(root, "music"), state: filepath.Join(root, "state", "likes.scdl"),
		db: filepath.Join(root, "rb", "master.db"), clock: time.Date(2026, 11, 21, 0, 30, 0, 0, time.UTC), files: map[string]engine.VerifiedMedia{}}
	for _, dir := range []string{lab.music, filepath.Dir(lab.state), filepath.Dir(lab.db), filepath.Join(root, "home")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lab.saveDB("library-1", nil)
	lab.addRow("1", filepath.Join(lab.music, "Old.mp3"), "2026-01-02T10:00:00.900Z")
	lab.addRow("2", "/elsewhere/Other.mp3", "2026-02-02T10:00:00.900Z")
	client := bridge.Client{PythonBin: python, PythonPath: stub}
	lab.use = RekordboxLikesImportUseCase{LikesBridge: client, RekordboxSourceImportUseCase: RekordboxSourceImportUseCase{
		Bridge: client, TagReader: stubTags{}, Location: time.UTC,
		Now:         func() time.Time { return lab.clock },
		CheckClosed: func(context.Context, string) error { return nil },
		CreateBackup: func(_ context.Context, _, root string, _ time.Time) (string, error) {
			lab.backups++
			return filepath.Join(root, "backup"), nil
		},
		FetchSoundCloudOrder: func(context.Context, config.Source) ([]engine.SoundCloudRemoteTrack, error) {
			var tracks []engine.SoundCloudRemoteTrack
			for _, id := range lab.feed {
				tracks = append(tracks, engine.SoundCloudRemoteTrack{ID: id})
			}
			return tracks, nil
		},
	}}
	lab.cfg = config.Config{
		Defaults:  config.Defaults{StateDir: filepath.Dir(lab.state)},
		Rekordbox: &config.RekordboxConfig{DBDir: filepath.Dir(lab.db), BackupDir: filepath.Join(root, "backups")},
		Sources: []config.Source{{ID: engine.LikesSourceID, Type: config.SourceTypeSoundCloud, Enabled: true, URL: likesTestURL, TargetDir: lab.music,
			StateFile: "likes.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}},
	}
	lab.saveRecord()
	return lab
}

type labDB struct {
	DBID     string           `json:"DBID"`
	Contents []map[string]any `json:"contents"`
}

func (l *likesLab) loadDB() labDB {
	l.Helper()
	data, err := os.ReadFile(l.db)
	var db labDB
	if err != nil || json.Unmarshal(data, &db) != nil {
		l.Fatal(err)
	}
	return db
}

func (l *likesLab) saveDB(id string, rows []map[string]any) {
	l.Helper()
	if rows == nil {
		rows = []map[string]any{}
	}
	data, _ := json.Marshal(labDB{id, rows})
	l.write(l.db, string(data))
}

func (l *likesLab) addRow(id, path, created string) {
	l.Helper()
	db := l.loadDB()
	l.saveDB(db.DBID, append(db.Contents, map[string]any{"ID": id, "UUID": "uuid-" + id, "FolderPath": path, "created_at": created, "StockDate": created[:10], "ReleaseYear": 1999, "Title": "kept"}))
}

func (l *likesLab) editRow(name string, edit func(map[string]any)) {
	l.Helper()
	db := l.loadDB()
	for _, row := range db.Contents {
		if filepath.Base(row["FolderPath"].(string)) == name+".mp3" {
			edit(row)
			l.saveDB(db.DBID, db.Contents)
			return
		}
	}
	l.Fatalf("no row %s", name)
}

func (l *likesLab) write(path, body string) {
	l.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		l.Fatal(err)
	}
}

// arrive publishes and delivers verified files named after their IDs.
func (l *likesLab) arrive(ids ...string) {
	l.Helper()
	for _, id := range ids {
		body := "audio " + id
		l.write(filepath.Join(l.music, id+".mp3"), body)
		l.files[id] = engine.VerifiedMedia{Path: id + ".mp3", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body))), Size: int64(len(body))}
	}
	l.saveRecord()
}

func (l *likesLab) saveRecord() {
	l.Helper()
	var state strings.Builder
	order := []string{}
	for id, file := range l.files {
		fmt.Fprintf(&state, "soundcloud %s %s\n", id, file.Path)
	}
	for _, id := range l.feed {
		if _, ok := l.files[id]; ok {
			order = append(order, id)
		}
	}
	record, _ := json.Marshal(map[string]any{"url": likesTestURL, "library": likesTestLibrary, "order": order, "files": l.files})
	l.write(l.state, state.String())
	l.write(l.state+".verified.json", string(record))
}

// approve writes the handoff format independently of the worker code.
func (l *likesLab) approve(ids ...string) string {
	l.Helper()
	a := engine.LikesApproval{Version: 1, SourceID: engine.LikesSourceID, URL: likesTestURL, Library: likesTestLibrary, Revision: strings.Repeat("a", 64), Feed: l.feed}
	for i := len(l.feed) - 1; i >= 0; i-- {
		if slices.Contains(ids, l.feed[i]) {
			a.Tracks = append(a.Tracks, engine.ApprovedLike{SoundCloudID: l.feed[i], Position: i + 1})
		}
	}
	return l.saveApproval(a)
}

func (l *likesLab) saveApproval(a engine.LikesApproval) string {
	l.Helper()
	a.Digest = ""
	data, _ := json.Marshal(a)
	a.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
	data, _ = json.Marshal(a)
	path := filepath.Join(l.root, a.Digest+".approval.json")
	l.write(path, string(data))
	return path
}

func (l *likesLab) try(approval string) (map[string]sourceimport.SlotResult, error) {
	l.Helper()
	req := RekordboxLikesImportRequest{Config: l.cfg, ApprovalPath: approval}
	plan, err := l.use.Plan(context.Background(), req)
	if err != nil {
		return nil, err
	}
	rows := map[string]sourceimport.SlotResult{}
	for _, row := range plan.Rows {
		rows[row.SoundCloudID] = row
	}
	_, err = l.use.Apply(context.Background(), req, plan)
	return rows, err
}

// run applies one import and checks the outcomes, written as "ID=outcome".
func (l *likesLab) run(approval string, want ...string) map[string]sourceimport.SlotResult {
	l.Helper()
	before := l.loadDB().Contents
	rows, err := l.try(approval)
	if err != nil {
		l.Fatal(err)
	}
	var got []string
	for id, row := range rows {
		got = append(got, id+"="+row.Outcome)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		l.Fatalf("outcomes %v, want %v (%+v)", got, want, rows)
	}
	l.unchanged(before)
	return rows
}

// unchanged requires every earlier row to keep all of its fields.
func (l *likesLab) unchanged(before []map[string]any) {
	l.Helper()
	after := l.loadDB().Contents
	if len(after) < len(before) {
		l.Fatal("collection rows removed")
	}
	for i, row := range before {
		a, _ := json.Marshal(row)
		b, _ := json.Marshal(after[i])
		if string(a) != string(b) {
			l.Fatalf("existing row changed\n%s\n%s", a, b)
		}
	}
}

// order checks the source folder newest first by stored Date Added.
func (l *likesLab) order(want ...string) {
	l.Helper()
	var rows []map[string]any
	for _, row := range l.loadDB().Contents {
		if strings.HasPrefix(row["FolderPath"].(string), l.music+"/") {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b map[string]any) int {
		return strings.Compare(b["created_at"].(string), a["created_at"].(string))
	})
	var got []string
	for _, row := range rows {
		got = append(got, strings.TrimSuffix(filepath.Base(row["FolderPath"].(string)), ".mp3"))
	}
	if !slices.Equal(got, want) {
		l.Fatalf("order %v, want %v", got, want)
	}
}

func (l *likesLab) ordinary(newOnly bool) (sourceimport.Plan, error) {
	l.Helper()
	req := RekordboxSourceImportRequest{Config: l.cfg, SourceID: engine.LikesSourceID, NewOnly: &newOnly}
	plan, err := l.use.RekordboxSourceImportUseCase.Plan(context.Background(), req)
	if err != nil {
		return plan, err
	}
	_, err = l.use.RekordboxSourceImportUseCase.Apply(context.Background(), req, plan)
	return plan, err
}

func (l *likesLab) ledger() string {
	return sourceimport.SlotLedgerPath(l.state, filepath.Dir(l.db))
}

func TestLikesImportReturnsLateTrackToItsReservedDate(t *testing.T) {
	l := newLikesLab(t)
	// Higher IDs are newer Likes, and feeds are newest first.
	l.feed = []string{"13", "12", "11"}
	l.arrive("11", "13")
	approval := l.approve("11", "12", "13")
	first := l.run(approval, "11=import", "12=waiting", "13=import")
	l.order("13", "11", "Old")
	if first["12"].CreatedAt <= first["11"].CreatedAt || first["12"].CreatedAt >= first["13"].CreatedAt {
		t.Fatalf("slot is not between its neighbours: %+v", first)
	}

	// A newer Like uses the ordinary import while 12 is present but reserved.
	l.clock = l.clock.Add(time.Second)
	l.feed = append([]string{"14"}, l.feed...)
	l.arrive("12", "14")
	before := l.loadDB().Contents
	plan, err := l.ordinary(true)
	if err != nil {
		t.Fatal(err)
	}
	l.unchanged(before)
	l.order("14", "13", "11", "Old")
	if plan.Rows[1].ID != "12" || plan.Rows[1].Status != sourceimport.StatusReserved || len(plan.Warnings) == 0 {
		t.Fatalf("reserved Like was not held: %+v", plan)
	}

	l.clock = l.clock.Add(72 * time.Hour)
	late := l.run("", "11=imported", "12=import", "13=imported")
	l.order("14", "13", "12", "11", "Old")
	if late["12"].CreatedAt != first["12"].CreatedAt || late["12"].StockDate != "2026-11-21" {
		t.Fatalf("late import did not use its slot: %+v", late["12"])
	}
	backups, saved := l.backups, l.loadDB()
	l.run(approval, "11=imported", "12=imported", "13=imported")
	if again := l.loadDB(); l.backups != backups || len(again.Contents) != len(saved.Contents) {
		t.Fatal("replay wrote again")
	}
}

func TestLikesImportRecoversInterruptedRunsAndRepairsInAnyOrder(t *testing.T) {
	for _, crash := range []string{"before_commit", "after_commit"} {
		t.Run(crash, func(t *testing.T) {
			l := newLikesLab(t)
			l.feed = []string{"16", "15", "14", "13", "12", "11"}
			l.arrive("11", "14")
			approval := l.approve(l.feed...)
			t.Setenv("FAKE_REKORDBOX_CRASH", crash)
			if _, err := l.try(approval); err == nil {
				t.Fatal("expected an interrupted helper")
			}
			t.Setenv("FAKE_REKORDBOX_CRASH", "")
			reserved, err := sourceimport.ReadSlotLedger(l.ledger(), filepath.Dir(l.db))
			if err != nil || len(reserved.Held()) != 6 {
				t.Fatalf("slots were not durable before the import: %+v %v", reserved, err)
			}
			slot := reserved.Find("12").CreatedAt
			l.clock = l.clock.Add(24 * time.Hour)
			outcome := "=import"
			if crash == "after_commit" {
				outcome = "=recover"
			}
			waiting := []string{"12=waiting", "13=waiting", "15=waiting", "16=waiting"}
			l.run("", append(waiting, "11"+outcome, "14"+outcome)...)
			l.order("14", "11", "Old")
			for _, id := range []string{"16", "13", "15", "12"} {
				l.clock = l.clock.Add(time.Hour)
				l.arrive(id)
				rows, err := l.try("")
				if err != nil || rows[id].Outcome != sourceimport.OutcomeImport {
					t.Fatalf("%s: %+v %v", id, rows[id], err)
				}
				if id == "12" && rows[id].CreatedAt != slot {
					t.Fatal("slot moved")
				}
			}
			l.order("16", "15", "14", "13", "12", "11", "Old")
		})
	}
}

// interrupted reserves 11 to 14 and stops the first import of 11 and 14.
func interrupted(t *testing.T, crash string) *likesLab {
	t.Helper()
	l := newLikesLab(t)
	l.feed = []string{"14", "13", "12", "11"}
	l.arrive("11", "14")
	approval := l.approve(l.feed...)
	t.Setenv("FAKE_REKORDBOX_CRASH", crash)
	if _, err := l.try(approval); err == nil {
		t.Fatal("expected an interrupted helper")
	}
	t.Setenv("FAKE_REKORDBOX_CRASH", "")
	return l
}

func (l *likesLab) slot(id string) sourceimport.Slot {
	l.Helper()
	ledger, err := sourceimport.ReadSlotLedger(l.ledger(), filepath.Dir(l.db))
	if err != nil || ledger.Find(id) == nil {
		l.Fatal("no slot", id, err)
	}
	return *ledger.Find(id)
}

// replace publishes other bytes for an ID under the same name.
func (l *likesLab) replace(id, body string) {
	l.Helper()
	l.write(filepath.Join(l.music, id+".mp3"), body)
	l.files[id] = engine.VerifiedMedia{Path: id + ".mp3", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body))), Size: int64(len(body))}
	l.saveRecord()
}

func TestLikesImportNeverAdoptsAForeignRow(t *testing.T) {
	l := interrupted(t, "before_commit")
	before := l.slot("11")
	if before.RowUUID == "" || before.RowUUID == l.slot("14").RowUUID {
		t.Fatal("row identities were not saved before the import")
	}
	// Same path, Date Added and day, but not this importer's row.
	l.addRow("50", filepath.Join(l.music, "11.mp3"), before.CreatedAt)
	l.run("", "11=refused", "12=refused", "13=refused", "14=refused")
	if after := l.slot("11"); after.State != sourceimport.SlotReserved || after.ContentID != "" || after.RowUUID != before.RowUUID {
		t.Fatalf("foreign row was adopted: %+v", after)
	}
	// Another batch is unaffected.
	l.feed = append([]string{"15"}, l.feed...)
	l.arrive("15")
	l.run(l.approve("15"), "11=refused", "12=refused", "13=refused", "14=refused", "15=import")
}

func TestLikesImportRequiresItsRowIdentityOnSiblings(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"13", "12", "11"}
	l.arrive("11", "13")
	l.run(l.approve(l.feed...), "11=import", "12=waiting", "13=import")
	l.arrive("12")
	l.editRow("11", func(row map[string]any) { row["UUID"] = "uuid-replaced" })
	l.run("", "11=refused", "12=refused", "13=imported")
}

func TestLikesImportRecoversOnlyTheExactCommittedFile(t *testing.T) {
	for name, damage := range map[string]func(*likesLab){
		"changed bytes":             func(l *likesLab) { l.write(filepath.Join(l.music, "11.mp3"), "audio 99") },
		"changed bytes and receipt": func(l *likesLab) { l.replace("11", "audio 99") },
		"changed receipt":           func(l *likesLab) { l.replace("11", "audio 99"); l.write(filepath.Join(l.music, "11.mp3"), "audio 11") },
		"missing receipt":           func(l *likesLab) { delete(l.files, "11"); l.saveRecord() },
		"missing file": func(l *likesLab) {
			if err := os.Remove(filepath.Join(l.music, "11.mp3")); err != nil {
				l.Fatal(err)
			}
		},
		"case alias of the file": func(l *likesLab) {
			l.addRow("50", filepath.Join(l.music, "11.MP3"), "2025-01-01T00:00:00.900Z")
		},
		"case alias of the folder": func(l *likesLab) {
			l.addRow("50", filepath.Join(l.root, "MUSIC", "11.mp3"), "2025-01-01T00:00:00.900Z")
		},
		"same date elsewhere": func(l *likesLab) { l.addRow("50", "/elsewhere/Same time.mp3", l.slot("11").CreatedAt) },
	} {
		t.Run(name, func(t *testing.T) {
			l := interrupted(t, "after_commit")
			saved := l.loadDB()
			damage(l)
			// The other committed track has its own proof and still recovers.
			l.run("", "11=refused", "12=waiting", "13=waiting", "14=recover")
			if slot := l.slot("11"); slot.State != sourceimport.SlotReserved || slot.ContentID != "" {
				t.Fatalf("adopted: %+v", slot)
			}
			// Undoing the damage lets the original import finish.
			l.saveDB(saved.DBID, saved.Contents)
			l.arrive("11")
			l.run("", "11=recover", "12=waiting", "13=waiting", "14=imported")
		})
	}
	for name, damage := range map[string]func(*likesLab){
		"duplicate UUID outside the folder": func(l *likesLab) {
			l.addRow("50", "/elsewhere/Copy.mp3", "2025-01-01T00:00:00.900Z")
			l.editRow("Copy", func(row map[string]any) { row["UUID"] = l.slot("11").RowUUID })
		},
		"row redated": func(l *likesLab) {
			l.editRow("11", func(row map[string]any) { row["created_at"] = "2025-01-01T00:00:00.900Z" })
		},
		"row moved out of the folder": func(l *likesLab) {
			l.editRow("11", func(row map[string]any) { row["FolderPath"] = "/elsewhere/11.mp3" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := interrupted(t, "after_commit")
			damage(l)
			l.arrive("12")
			// The batch lost a neighbour, so nothing new may join it.
			l.run("", "11=refused", "12=refused", "13=refused", "14=recover")
		})
	}
}

func TestLikesImportKeepsTheFileFirstBoundToASlot(t *testing.T) {
	l := interrupted(t, "before_commit")
	bound := l.slot("11")
	l.replace("11", "audio 99")
	l.run("", "11=refused", "12=waiting", "13=waiting", "14=import")
	if slot := l.slot("11"); *slot.File != *bound.File || slot.RowUUID != bound.RowUUID {
		t.Fatalf("pending slot was rebound: %+v", slot)
	}
	l.arrive("11")
	l.run("", "11=import", "12=waiting", "13=waiting", "14=imported")
	for _, row := range l.loadDB().Contents {
		if filepath.Base(row["FolderPath"].(string)) == "11.mp3" && row["UUID"] != bound.RowUUID {
			t.Fatalf("retry used another identity: %+v", row)
		}
	}
	l.order("14", "11", "Old")
}

func TestLikesImportRefusesACaseAliasAlreadyInTheCollection(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"12", "11"}
	l.run(l.approve(l.feed...), "11=waiting", "12=waiting")
	l.arrive("11", "12")
	l.addRow("50", filepath.Join(l.root, "MUSIC", "11.MP3"), "2025-01-01T00:00:00.900Z")
	l.run("", "11=refused", "12=import")
}

func TestLikesImportPreviewNeverOpensTheSelectedLibrary(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"11"}
	l.arrive("11")
	log := filepath.Join(l.root, "opened")
	t.Setenv("FAKE_REKORDBOX_OPENED", log)
	if _, err := l.use.Plan(context.Background(), RekordboxLikesImportRequest{Config: l.cfg, ApprovalPath: l.approve("11")}); err != nil {
		t.Fatal(err)
	}
	opened, err := os.ReadFile(log)
	if err != nil || len(opened) == 0 || strings.Contains(string(opened), filepath.Dir(l.db)) {
		t.Fatalf("preview opened the selected library: %s %v", opened, err)
	}
}

func TestLikesImportNewBatchFollowsPendingSlots(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"13", "12", "11"}
	l.arrive("11")
	l.run(l.approve(l.feed...), "11=import", "12=waiting", "13=waiting")
	// The clock has not moved past the pending slots.
	l.feed = append([]string{"15", "14"}, l.feed...)
	l.arrive("15")
	// 12 is approved again. Its first slot still applies.
	l.run(l.approve("12", "14", "15"), "11=imported", "12=waiting", "13=waiting", "14=waiting", "15=import")
	l.arrive("12", "13", "14")
	l.run("", "11=imported", "12=import", "13=import", "14=import", "15=imported")
	l.order("15", "14", "13", "12", "11", "Old")
}

func TestOrdinaryLikesImportFollowsPendingSlots(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"13", "12", "11"}
	l.arrive("11")
	l.run(l.approve(l.feed...), "11=import", "12=waiting", "13=waiting")
	// The clock is still before both pending slots.
	l.feed = append([]string{"14"}, l.feed...)
	l.arrive("14")
	if _, err := l.ordinary(true); err != nil {
		t.Fatal(err)
	}
	l.arrive("12", "13")
	l.run("", "11=imported", "12=import", "13=import")
	l.order("14", "13", "12", "11", "Old")
}

func TestLikesImportSkipAndRestoreKeepTheSlot(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"13", "12", "11"}
	l.arrive("11", "13")
	slot := l.run(l.approve(l.feed...), "11=import", "12=waiting", "13=import")["12"].CreatedAt
	if err := l.use.SetSkipped(l.cfg, "12", true, false); err != nil {
		t.Fatal(err)
	}
	l.arrive("12")
	l.run("", "11=imported", "12=skipped", "13=imported")
	if plan, err := l.ordinary(true); err != nil || plan.HasChanges() {
		t.Fatalf("skipped Like was imported elsewhere: %+v %v", plan, err)
	}
	if err := l.use.SetSkipped(l.cfg, "12", false, true); err != nil {
		t.Fatal(err)
	}
	l.run("", "11=imported", "12=skipped", "13=imported") // The dry run changed nothing.
	if err := l.use.SetSkipped(l.cfg, "12", false, false); err != nil {
		t.Fatal(err)
	}
	if row := l.run("", "11=imported", "12=import", "13=imported")["12"]; row.CreatedAt != slot {
		t.Fatal("restored Like lost its slot")
	}
	for _, id := range []string{"12", "99", ""} {
		if err := l.use.SetSkipped(l.cfg, id, true, false); err == nil {
			t.Fatalf("skipped %q", id)
		}
	}
}

func TestLikesImportRefusesOnlyTheAffectedLike(t *testing.T) {
	for name, damage := range map[string]func(*likesLab, string){
		"other bytes": func(l *likesLab, path string) { l.write(path, "audio 99") },
		"other size":  func(l *likesLab, path string) { l.write(path, "audio 12 and more") },
		"symlink": func(l *likesLab, path string) {
			l.write(path+".real", "audio 12")
			if err := errors.Join(os.Remove(path), os.Symlink(path+".real", path)); err != nil {
				l.Fatal(err)
			}
		},
		"path already imported": func(l *likesLab, path string) { l.addRow("50", path, "2025-01-01T00:00:00.900Z") },
		"exact date used elsewhere": func(l *likesLab, _ string) {
			ledger, err := sourceimport.ReadSlotLedger(l.ledger(), filepath.Dir(l.db))
			if err != nil {
				l.Fatal(err)
			}
			l.addRow("50", "/elsewhere/Same time.mp3", ledger.Find("12").CreatedAt)
		},
		"likes order changed": func(l *likesLab, _ string) {
			l.feed = []string{"12", "14", "13", "11"}
			l.saveRecord()
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLikesLab(t)
			l.feed = []string{"14", "13", "12", "11"}
			l.arrive("11", "13")
			l.run(l.approve(l.feed...), "11=import", "12=waiting", "13=import", "14=waiting")
			l.arrive("12", "14")
			damage(l, filepath.Join(l.music, "12.mp3"))
			want := "14=import"
			if name == "likes order changed" {
				want = "14=refused" // It also moved relative to 12.
			}
			l.run("", "11=imported", "12=refused", "13=imported", want)
		})
	}
}

func TestLikesImportRefusesStaleSurroundings(t *testing.T) {
	remove := func(name string) func(*likesLab) {
		return func(l *likesLab) {
			db := l.loadDB()
			l.saveDB(db.DBID, slices.DeleteFunc(db.Contents, func(row map[string]any) bool {
				return filepath.Base(row["FolderPath"].(string)) == name+".mp3"
			}))
		}
	}
	redate := func(name string) func(*likesLab) {
		return func(l *likesLab) {
			l.editRow(name, func(row map[string]any) { row["created_at"] = "2026-01-02T10:00:01.900Z" })
		}
	}
	for name, damage := range map[string]func(*likesLab){
		"anchor redated": redate("Old"),
		"anchor removed": remove("Old"),
		"anchor moved": func(l *likesLab) {
			l.editRow("Old", func(row map[string]any) { row["FolderPath"] = l.music + "/Moved.mp3" })
		},
		"sibling redated": redate("11"),
		"sibling removed": remove("13"),
		"sibling day changed": func(l *likesLab) {
			l.editRow("13", func(row map[string]any) { row["StockDate"] = "2026-11-20" })
		},
		"unrelated row in range": func(l *likesLab) {
			l.addRow("50", l.music+"/Legacy.mp3", "2026-11-21T00:30:01.950Z")
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLikesLab(t)
			l.feed = []string{"13", "12", "11"}
			l.arrive("11", "13")
			l.run(l.approve(l.feed...), "11=import", "12=waiting", "13=import")
			l.clock = l.clock.Add(time.Hour)
			l.arrive("12")
			damage(l)
			before := l.loadDB()
			rows, err := l.try("")
			if err != nil || rows["12"].Outcome != sourceimport.OutcomeRefused || rows["12"].Reason == "" {
				t.Fatalf("expected an explicit refusal: %+v %v", rows["12"], err)
			}
			if after := l.loadDB(); len(after.Contents) != len(before.Contents) {
				t.Fatal("refused Like was written")
			}
			// A later approval is unaffected.
			l.feed = append([]string{"14"}, l.feed...)
			l.arrive("14")
			rows, err = l.try(l.approve("14"))
			if err != nil || rows["14"].Outcome != sourceimport.OutcomeImport {
				t.Fatalf("unrelated Like became unavailable: %+v %v", rows, err)
			}
		})
	}
}

func TestLikesImportNeverClaimsALegacyGap(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"14", "13", "12", "11"}
	l.arrive("11", "13")
	// Imported before reservations existed, with room between them.
	l.addRow("11", filepath.Join(l.music, "11.mp3"), "2026-03-01T10:00:00.900Z")
	l.addRow("13", filepath.Join(l.music, "13.mp3"), "2026-03-01T11:00:00.900Z")
	l.arrive("12", "14")
	l.run(l.approve(l.feed...), "11=not_reserved", "12=not_reserved", "13=not_reserved", "14=import")
	l.order("14", "13", "11", "Old")
	// Without a slot, the ordinary guard applies unchanged.
	before := l.loadDB().Contents
	if _, err := l.ordinary(true); err != nil {
		t.Fatal(err)
	}
	l.unchanged(before)
	l.order("12", "14", "13", "11", "Old")
}

func TestLikesImportWithoutItsLedger(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"13", "12", "11"}
	l.arrive("11", "13")
	approval := l.approve(l.feed...)
	l.run(approval, "11=import", "12=waiting", "13=import")
	l.arrive("12")
	data, err := os.ReadFile(l.ledger())
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(l.ledger()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger is not private: %v %v", info, err)
	}
	for name, body := range map[string]string{
		"slot moved": strings.Replace(string(data), "2026-11-21T00:30:02", "2026-11-21T00:30:09", 1),
		"truncated":  string(data[:len(data)-2]),
		"extra key":  strings.Replace(string(data), "{", `{"extra":1,`, 1),
	} {
		l.write(l.ledger(), body)
		if _, err := l.try(""); err == nil {
			t.Fatalf("%s: accepted a damaged ledger", name)
		}
		if _, err := l.ordinary(true); err == nil {
			t.Fatalf("%s: ordinary import ignored a damaged ledger", name)
		}
	}
	if err := os.Remove(l.ledger()); err != nil {
		t.Fatal(err)
	}
	if _, err := l.try(""); err == nil {
		t.Fatal("retried without reservations")
	}
	l.run(approval, "11=not_reserved", "12=not_reserved", "13=not_reserved")
	l.order("13", "11", "Old")
}

func TestLikesImportRejectsForeignInputs(t *testing.T) {
	for name, change := range map[string]func(*likesLab, *string){
		"altered approval": func(l *likesLab, path *string) {
			data, _ := os.ReadFile(*path)
			l.write(*path, strings.Replace(string(data), `"position":2`, `"position":1`, 1))
		},
		"approval symlink": func(l *likesLab, path *string) {
			link := filepath.Join(l.root, "link.json")
			if err := os.Symlink(*path, link); err != nil {
				l.Fatal(err)
			}
			*path = link
		},
		"other account": func(l *likesLab, _ *string) { l.cfg.Sources[0].URL = "https://soundcloud.com/someone/likes" },
		"not a likes URL": func(l *likesLab, _ *string) {
			l.cfg.Sources[0].URL = "https://soundcloud.com/listener/sets/mix"
		},
		"other source ID": func(l *likesLab, _ *string) { l.cfg.Sources[0].ID = "likes" },
		"append-only":     func(l *likesLab, _ *string) { l.cfg.Sources[0].Sync.AppendOnly = true },
		"append-only folder": func(l *likesLab, _ *string) {
			l.cfg.Sources = append(l.cfg.Sources, config.Source{ID: "protected", TargetDir: filepath.Join(l.music, "protected"), Sync: config.SyncPolicy{AppendOnly: true}})
		},
		"append-only folder alias": func(l *likesLab, _ *string) {
			l.cfg.Sources = append(l.cfg.Sources, config.Source{ID: "protected", TargetDir: filepath.Join(l.root, "MUSIC", "protected"), Sync: config.SyncPolicy{AppendOnly: true}})
		},
		"missing record": func(l *likesLab, _ *string) {
			if err := os.Remove(l.state + ".verified.json"); err != nil {
				l.Fatal(err)
			}
		},
		"record from another library": func(l *likesLab, _ *string) {
			data, _ := os.ReadFile(l.state + ".verified.json")
			l.write(l.state+".verified.json", strings.Replace(string(data), likesTestLibrary, "/srv/other", 1))
		},
		"Rekordbox open": func(l *likesLab, _ *string) {
			l.use.CheckClosed = func(context.Context, string) error { return errors.New("open") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLikesLab(t)
			l.feed = []string{"12", "11"}
			l.arrive("11")
			approval := l.approve(l.feed...)
			change(l, &approval)
			if _, err := l.try(approval); err == nil {
				t.Fatal("accepted")
			}
			if _, err := os.Lstat(l.ledger()); !os.IsNotExist(err) || l.backups != 0 || len(l.loadDB().Contents) != 2 {
				t.Fatal("refused run wrote something")
			}
		})
	}
	t.Run("another Rekordbox library", func(t *testing.T) {
		l := newLikesLab(t)
		l.feed = []string{"12", "11"}
		l.arrive("11")
		l.run(l.approve(l.feed...), "11=import", "12=waiting")
		l.cfg.Sources[0].URL = "https://soundcloud.com/someone/likes"
		if err := l.use.SetSkipped(l.cfg, "12", true, false); err == nil {
			t.Fatal("skipped a reservation from another account")
		}
		l.cfg.Sources[0].URL = likesTestURL
		l.saveDB("library-2", l.loadDB().Contents)
		if _, err := l.try(""); err == nil {
			t.Fatal("accepted a replaced library")
		}
	})
}

func TestLikesImportPlansAndConcurrentWriters(t *testing.T) {
	l := newLikesLab(t)
	l.feed = []string{"12", "11"}
	l.arrive("11")
	ctx := context.Background()
	req := RekordboxLikesImportRequest{Config: l.cfg, ApprovalPath: l.approve(l.feed...)}
	plan, err := l.use.Plan(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	ordinaryReq := RekordboxSourceImportRequest{Config: l.cfg, SourceID: engine.LikesSourceID}
	ordinary, err := l.use.RekordboxSourceImportUseCase.Plan(ctx, ordinaryReq)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(l.state))
	if err != nil || len(entries) != 2 {
		t.Fatalf("planning wrote files: %v %v", entries, err)
	}
	release, busy, err := engine.TryLockSourceState(l.ledger())
	if err != nil || busy {
		t.Fatal(err)
	}
	if _, err := l.use.Apply(ctx, req, plan); err == nil {
		t.Fatal("ignored the lock")
	}
	if _, err := l.use.RekordboxSourceImportUseCase.Apply(ctx, ordinaryReq, ordinary); err == nil {
		t.Fatal("ordinary import ignored the lock")
	}
	release()
	l.arrive("12")
	if _, err := l.use.Apply(ctx, req, plan); err == nil || !strings.Contains(err.Error(), "changed since planning") {
		t.Fatalf("applied a stale plan: %v", err)
	}
	if err := os.Remove(filepath.Join(l.music, "12.mp3")); err != nil {
		t.Fatal(err)
	}
	l.run(req.ApprovalPath, "11=import", "12=waiting")
	if _, err := l.use.RekordboxSourceImportUseCase.Apply(ctx, ordinaryReq, ordinary); err == nil || !strings.Contains(err.Error(), "reserved since planning") {
		t.Fatalf("ordinary import took a reserved range: %v", err)
	}
	if _, err := l.ordinary(false); !errors.Is(err, errReservedReorder) {
		t.Fatalf("reordered around a pending slot: %v", err)
	}
}
