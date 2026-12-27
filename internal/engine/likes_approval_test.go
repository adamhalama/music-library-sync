package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
)

func approvalFixture(t *testing.T, ids ...string) (*likesPublication, *PublicationRequest, string) {
	t.Helper()
	p := &likesPublication{library: "/lib", path: filepath.Join(t.TempDir(), "likes.scdl"), url: "https://soundcloud.com/u/likes", feedOrder: []string{"14", "13", "12", "13", "11"}}
	r, err := NewPublicationRequest(config.Source{ID: LikesSourceID}, strings.Repeat("a", 64), ids, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.saveApproval(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(p.path + ".*.approval.json")
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	return p, r, paths[0]
}

func TestLikesApprovalIsFrozenAndNeverReplaced(t *testing.T) {
	p, r, path := approvalFixture(t, "11", "13")
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ReadLikesApproval(path)
	// 13 repeats in the feed. Its first position is the approved one.
	if err != nil || len(a.Tracks) != 2 || a.Tracks[0] != (ApprovedLike{"11", 5}) || a.Tracks[1] != (ApprovedLike{"13", 2}) || len(a.Feed) != 5 {
		t.Fatalf("%+v %v", a, err)
	}
	if err := p.saveApproval(context.Background(), r); err != nil {
		t.Fatal("identical approval was not reused:", err)
	}

	elsewhere := filepath.Join(t.TempDir(), "victim")
	for name, occupy := range map[string]func() error{
		"different file": func() error { return os.WriteFile(path, []byte("{}"), 0o600) },
		"dangling symlink": func() error {
			// The cases run in any order, and another one creates this file.
			if err := os.RemoveAll(elsewhere); err != nil {
				return err
			}
			return os.Symlink(elsewhere, path)
		},
		"symlink to approval": func() error {
			if err := os.WriteFile(elsewhere, saved, 0o600); err != nil {
				return err
			}
			return os.Symlink(elsewhere, path)
		},
	} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := occupy(); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Lstat(path)
		if err := p.saveApproval(context.Background(), r); err == nil {
			t.Fatalf("%s: replaced or accepted", name)
		}
		if after, err := os.Lstat(path); err != nil || !os.SameFile(before, after) {
			t.Fatalf("%s: path changed", name)
		}
		if name == "dangling symlink" {
			if _, err := os.Lstat(elsewhere); !os.IsNotExist(err) {
				t.Fatal("wrote through a symlink")
			}
		}
	}
}

func TestLikesApprovalRejectsAlteredContents(t *testing.T) {
	_, _, path := approvalFixture(t, "11", "13")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{
		{`"position":5`, `"position":4`},
		{`"soundcloudId":"11"`, `"soundcloudId":"12"`},
		{`"feed":["14","13"`, `"feed":["13","14"`},
		{`/u/likes`, `/v/likes`},
		{`"version":1`, `"version":1,"version":1`},
		{`"version":1`, `"version":1,"date":"2026-01-01"`},
		{`{"version"`, ` {"version"`},
	} {
		altered := strings.Replace(string(data), change[0], change[1], 1)
		if altered == string(data) {
			t.Fatal("fixture changed", change)
		}
		if err := os.WriteFile(path, []byte(altered), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadLikesApproval(path); err == nil {
			t.Fatalf("accepted %v", change)
		}
	}
	// A matching digest does not excuse invalid contents.
	for name, change := range map[string]func(*LikesApproval){
		"source":       func(a *LikesApproval) { a.SourceID = "other" },
		"set URL":      func(a *LikesApproval) { a.URL = "https://soundcloud.com/u/sets/x" },
		"library":      func(a *LikesApproval) { a.Library = "lib" },
		"revision":     func(a *LikesApproval) { a.Revision = "" },
		"no tracks":    func(a *LikesApproval) { a.Tracks = nil },
		"newest first": func(a *LikesApproval) { a.Tracks[0], a.Tracks[1] = a.Tracks[1], a.Tracks[0] },
		"repeat":       func(a *LikesApproval) { a.Tracks[1].Position = 4 },
		"leading zero": func(a *LikesApproval) { a.Feed[4], a.Tracks[0].SoundCloudID = "011", "011" },
		"not decimal":  func(a *LikesApproval) { a.Feed[0] = "1e3" },
	} {
		var a LikesApproval
		if err := json.Unmarshal(data, &a); err != nil {
			t.Fatal(err)
		}
		change(&a)
		a.Digest = a.digest()
		if a.Validate() == nil {
			t.Fatalf("accepted %s", name)
		}
	}
}

func TestLoadVerifiedLikesReturnsOnlyCommittedFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "likes.scdl")
	file := func(name string) string {
		return `{"path":"` + name + `","sha256":"` + strings.Repeat("a", 64) + `","size":1,"isrc":""}`
	}
	write := func(state, record string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".verified.json", []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	record := `{"url":"https://soundcloud.com/u/likes","library":"/lib","order":["12","11"],"files":{"11":` + file("a.mp3") + `,"12":` + file("b.mp3") + `}}`
	write("soundcloud 11 a.mp3\n", record)
	likes, err := LoadVerifiedLikes(path, "https://soundcloud.com/u/likes", "/lib")
	if err != nil || len(likes.Files) != 1 || likes.Files["11"].Path != "a.mp3" || len(likes.Order) != 1 {
		t.Fatalf("%+v %v", likes, err)
	}
	if data, err := os.ReadFile(path + ".verified.json"); err != nil || !bytes.Equal(data, []byte(record)) {
		t.Fatal("record changed", err)
	}
	write("soundcloud 11 a.mp3\nsoundcloud 12 A.mp3\n", strings.Replace(record, "b.mp3", "A.mp3", 1))
	if _, err := LoadVerifiedLikes(path, "https://soundcloud.com/u/likes", "/lib"); err == nil {
		t.Fatal("accepted two IDs for one file")
	}
	if err := os.Remove(path + ".verified.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadVerifiedLikes(path, "https://soundcloud.com/u/likes", "/lib"); err == nil {
		t.Fatal("accepted a missing record")
	}
}

func TestFirstApprovalInitializesOnlyMissingRecords(t *testing.T) {
	p, r, _ := approvalFixture(t, "11", "13")
	record, state := p.path+".verified.json", p.path
	likes, err := LoadVerifiedLikes(p.path, p.url, p.library)
	if err != nil || len(likes.Files) != 0 || len(likes.Order) != 0 {
		t.Fatalf("no usable empty record: %+v %v", likes, err)
	}
	for _, path := range []string{record, state} {
		if info, err := os.Lstat(path); err != nil || info.Mode() != 0o600 {
			t.Fatal("not a private regular file", info, err)
		}
	}
	if _, err := LoadVerifiedLikes(p.path, "https://soundcloud.com/other/likes", p.library); err == nil {
		t.Fatal("the empty record is not bound to its source")
	}

	// Existing contents survive, whichever of the two files is present.
	kept := map[string]string{
		record: `{"url":"https://soundcloud.com/u/likes","library":"/lib","files":{"11":{"path":"a.mp3","sha256":"` + strings.Repeat("a", 64) + `","size":1,"isrc":""}}}`,
		state:  "soundcloud 11 a.mp3\n",
	}
	for _, removed := range []string{"", state} {
		for path, body := range kept {
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if removed != "" {
			if err := os.Remove(removed); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.saveApproval(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		for path, body := range kept {
			if path == removed {
				body = ""
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != body {
				t.Fatalf("%s: %q %v", path, data, err)
			}
		}
	}

	elsewhere := filepath.Join(t.TempDir(), "victim")
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, record); err != nil {
		t.Fatal(err)
	}
	if err := p.saveApproval(context.Background(), r); err == nil {
		t.Fatal("accepted a dangling record")
	}
	if _, err := os.Lstat(elsewhere); !os.IsNotExist(err) {
		t.Fatal("wrote through a symlink")
	}
}

func TestIdenticalApprovalIsSyncedAgain(t *testing.T) {
	p, r, path := approvalFixture(t, "11")
	var events bytes.Buffer
	r.events = json.NewEncoder(&events)
	original := syncExistingFn
	t.Cleanup(func() { syncExistingFn = original })
	var synced []string
	syncExistingFn = func(name string) error { synced = append(synced, name); return original(name) }
	if err := p.saveApproval(context.Background(), r); err != nil || len(synced) != 3 || synced[0] != path {
		t.Fatalf("existing files were not synced: %v %v", synced, err)
	}
	// An approval that may not survive a power loss is not reported as saved.
	events.Reset()
	syncExistingFn = func(string) error { return io.ErrClosedPipe }
	if err := p.saveApproval(context.Background(), r); err == nil || events.Len() != 0 {
		t.Fatalf("reported an unsynced approval: %q %v", events.String(), err)
	}
}
