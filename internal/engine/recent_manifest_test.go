package engine

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestReadRecentManifest(t *testing.T) {
	sum := strings.Repeat("a", 64)
	valid := `{"version":1,"sourceId":"soundcloud-likes","url":"https://soundcloud.com/example/likes","library":"/srv/library",` +
		`"batches":[{"revision":"` + sum + `","selected":[{"soundcloudId":"123","position":2},{"soundcloudId":"99","position":3}],"window":["500","200","123","150","99"]}],` +
		`"files":{"123":{"path":"one.mp3","size":123,"sha256":"` + sum + `"}}}`
	path := filepath.Join(t.TempDir(), "recent.json")
	read := func(body string) (RecentManifest, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return ReadRecentManifest(path)
	}
	m, err := read(valid)
	if err != nil {
		t.Fatal(err)
	}
	if m.Files["123"] != (VerifiedMedia{Path: "one.mp3", Size: 123, SHA256: sum}) || !slices.Equal(m.Likes().Order, []string{"500", "200", "123", "150", "99"}) {
		t.Fatalf("%+v", m)
	}
	withWindow := m.Batches[0].Digest(m.URL, m.Library)
	m, err = read(strings.Replace(valid, `,"window":["500","200","123","150","99"]`, "", 1))
	if err != nil || m.Batches[0].Digest(m.URL, m.Library) != withWindow || !slices.Equal(m.Likes().Order, []string{"123", "99"}) {
		t.Fatalf("a missing window changed the batch: %+v %v", m, err)
	}

	for name, change := range map[string][2]string{
		"version":              {`"version":1`, `"version":2`},
		"source":               {`"soundcloud-likes"`, `"likes"`},
		"url":                  {`example/likes`, `example/tracks`},
		"relative library":     {`"/srv/library"`, `"srv/library"`},
		"unknown field":        {`"version":1`, `"version":1,"feed":[]`},
		"unknown batch field":  {`"window"`, `"digest"`},
		"revision":             {`"revision":"a`, `"revision":"A`},
		"repeated ID":          {`"99","position":3`, `"123","position":3`},
		"position order":       {`"position":3`, `"position":2`},
		"no position":          {`"position":2`, `"position":0`},
		"leading zero":         {`"soundcloudId":"99"`, `"soundcloudId":"099"`},
		"selected not visible": {`"150","99"`, `"150"`},
		"window order":         {`"123","150","99"`, `"99","150","123"`},
		"repeated in window":   {`"500","200"`, `"500","500"`},
		"file of no batch":     {`"files":{"123"`, `"files":{"200"`},
		"file in a folder":     {`"one.mp3"`, `"sub/one.mp3"`},
		"file outside":         {`"one.mp3"`, `"../one.mp3"`},
		"absolute file":        {`"one.mp3"`, `"/one.mp3"`},
		"hidden file":          {`"one.mp3"`, `".one.mp3"`},
		"not audio":            {`"one.mp3"`, `"one.txt"`},
		"empty file":           {`"size":123`, `"size":0`},
		"file digest":          {`"sha256":"a`, `"sha256":"g`},
		"shared file name": {`"files":{`, `"files":{"99":{"path":"ONE.mp3","size":1,"sha256":"` +
			sum + `"},`},
		"no files": {`"files":`, `"files":null,"files2":`},
	} {
		body := strings.Replace(valid, change[0], change[1], 1)
		if body == valid {
			t.Fatalf("%s changed nothing", name)
		}
		if _, err := read(body); err == nil {
			t.Errorf("accepted: %s", name)
		}
	}
	for name, body := range map[string]string{"trailing data": valid + "{}", "truncated": valid[:len(valid)-1], "empty": "", "no batches": `{"version":1,"sourceId":"soundcloud-likes","url":"https://soundcloud.com/example/likes","library":"/srv","batches":[],"files":{}}`} {
		if _, err := read(body); err == nil {
			t.Errorf("accepted: %s", name)
		}
	}

	if _, err := read(valid); err != nil {
		t.Fatal(err)
	}
	link := path + ".link"
	if err := os.Symlink(path, link); err == nil {
		if _, err := ReadRecentManifest(link); err == nil {
			t.Error("accepted a symlink")
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadRecentManifest(path); err == nil {
			t.Error("accepted a file that others can read")
		}
	}
}
