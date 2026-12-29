package librarysync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestPeerRecordSSH(t *testing.T) {
	cfg, _ := libraryFixture(t)
	p := &cfg.LibrarySync.Peer
	p.SSHHost = "server"
	p.Root = "/srv/music library"
	p.UDLPath = "/opt/a 'quoted' tool/udl"
	p.UDLConfig = "/srv/it's $(false)/config.yaml"
	l := fixtureLibrary(t, cfg)
	ssh := l.peer.(sshFS)
	calls := 0
	wantBase := sshBaseArgs("server")
	ssh.run = func(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatalf("call %d missing SSH deadline", calls)
		}
		if len(args) != len(wantBase)+1 || !reflect.DeepEqual(args[:len(wantBase)], wantBase) {
			t.Fatalf("ssh: %q", args)
		}
		cmd := args[len(wantBase)]
		const libPrefix = `'/opt/a '"'"'quoted'"'"' tool/udl' --config '/srv/it'"'"'s $(false)/config.yaml' library `
		const prefix = libPrefix + `append-only `
		switch {
		case cmd == prefix+"ids --protected-only --expect-root '/srv/music library' --json" && in == nil:
			return json.NewEncoder(out).Encode(IDsResponse{
				Version:       PolicyVersion,
				Root:          "/srv/music library",
				Paths:         map[string]ProviderMapping{"metadata": {Reason: "protected"}},
				AppendFolders: []AppendFolderPolicy{{Source: "archive", Path: "archive", Exact: true}},
				ArchiveOnly:   []string{},
				Unresolved:    []string{},
			})
		case cmd == prefix+"ids --source 'archive' --json" && in == nil:
			return json.NewEncoder(out).Encode(IDsResponse{
				Version:       PolicyVersion,
				Root:          "/srv/music library",
				Paths:         map[string]ProviderMapping{trackName: {ProviderID: "123"}},
				AppendFolders: []AppendFolderPolicy{{Source: "archive", Path: "archive", Exact: true}},
				ArchiveOnly:   []string{},
				Unresolved:    []string{},
			})
		case cmd == prefix+"check-record --source 'archive'":
			return json.NewEncoder(out).Encode([]RecordResult{{RelativePath: trackName, WouldRecordID: "123"}})
		case cmd == prefix+"record --source 'archive'":
			var entries []RecordEntry
			if err := json.NewDecoder(in).Decode(&entries); err != nil || !reflect.DeepEqual(entries, []RecordEntry{trackEntry()}) {
				t.Fatalf("stdin: %+v %v", entries, err)
			}
			return json.NewEncoder(out).Encode([]RecordResult{{RelativePath: trackName, RecordedID: "123"}})
		case cmd == prefix+"receive --source 'archive'":
			raw, err := io.ReadAll(in)
			if err != nil {
				t.Fatal(err)
			}
			line, body, ok := strings.Cut(string(raw), "\n")
			if !ok || body != "music" {
				t.Fatalf("receive stdin: %q", string(raw))
			}
			var req ReceiveRequest
			if err := json.Unmarshal([]byte(line), &req); err != nil || req.RelativePath != trackName || req.Size != 5 || req.ProviderID != "123" {
				t.Fatalf("receive header: %+v %v", req, err)
			}
			return json.NewEncoder(out).Encode(RecordResult{RelativePath: trackName, RecordedID: "123"})
		case cmd == libPrefix+"quarantine --expect-root '/srv/music library'":
			var entries []QuarantineEntry
			if err := json.NewDecoder(in).Decode(&entries); err != nil || len(entries) != 1 || entries[0].Path != "sets/a.mp3" {
				t.Fatalf("quarantine stdin: %+v %v", entries, err)
			}
			return json.NewEncoder(out).Encode([]QuarantineResult{{Path: "sets/a.mp3", Status: "quarantined", Quarantine: "/srv/music library/.udl-quarantine/run/sets/a.mp3"}})
		default:
			t.Fatalf("unexpected command: %s", cmd)
			return nil
		}
	}
	l.peer = ssh
	peer, err := l.recordPeer()
	if err != nil {
		t.Fatal(err)
	}
	scoped, _, err := l.withPeerPolicy(context.Background())
	if err != nil || !scoped.protected("metadata") {
		t.Fatalf("protected paths %v", err)
	}
	ids, err := peer.ids(context.Background(), "archive")
	if err != nil || ids.Paths[trackName].ProviderID != "123" {
		t.Fatalf("ids: %+v %v", ids, err)
	}
	preview, err := peer.record(context.Background(), "archive", []RecordEntry{trackEntry()}, true)
	if err != nil || len(preview) != 1 || preview[0].WouldRecordID != "123" || preview[0].RecordedID != "" {
		t.Fatalf("preview: %v %v", preview, err)
	}
	results, err := peer.record(context.Background(), "archive", []RecordEntry{trackEntry()}, false)
	if err != nil || len(results) != 1 || results[0].RecordedID != "123" {
		t.Fatalf("result: %v %v", results, err)
	}
	recv, err := peer.receive(context.Background(), "archive", ReceiveRequest{RelativePath: trackName, SHA256: trackEntry().SHA256, Size: 5, ProviderID: "123"}, strings.NewReader("music"))
	if err != nil || recv.RecordedID != "123" {
		t.Fatalf("receive: %+v %v", recv, err)
	}
	qres, err := peer.quarantine(context.Background(), "/srv/music library", []QuarantineEntry{{Path: "sets/a.mp3", Size: 5, SHA256: trackEntry().SHA256}})
	if err != nil || len(qres) != 1 || qres[0].Status != "quarantined" || calls != 6 {
		t.Fatalf("quarantine: %+v %v calls %d", qres, err, calls)
	}
}

func TestPeerRecordFailureIsNotRetried(t *testing.T) {
	for _, response := range []string{"error", "null", "[]", "{} {}", "[{}]", `[{"relative_path":"wrong","recorded_id":"123"}]`} {
		cfg, l := libraryFixture(t)
		calls := 0
		p := recordPeer{run: func(_ context.Context, _ []string, in io.Reader, out io.Writer) error {
			calls++
			if response == "error" {
				return errors.New("offline")
			}
			_, err := io.WriteString(out, response)
			return err
		}}
		report := TransferReport{Items: []TransferItem{{Path: trackName, Direction: "local_to_peer", Outcome: outcomePresent, sum: trackEntry().SHA256}}}
		_ = l.recordTransfers(context.Background(), &report, 0, "archive", false, p, sourceIDs{resp: IDsResponse{Paths: map[string]ProviderMapping{trackName: {ProviderID: "123"}}}}, sourceIDs{})
		if report.Unrecorded != 1 || report.Items[0].IDNotRecorded == "" || calls != 1 {
			t.Errorf("%q %+v calls %d", response, report, calls)
		}
		_, err := p.ids(context.Background(), "archive")
		if err == nil || calls != 2 {
			t.Errorf("%q ids error %v calls %d", response, err, calls)
		}
		report = TransferReport{Items: []TransferItem{{Path: trackName, Direction: "peer_to_local", Outcome: outcomePresent}}}
		_ = l.recordTransfers(context.Background(), &report, 0, "archive", false, p, sourceIDs{}, sourceIDs{err: err})
		if report.Unrecorded != 1 || strings.TrimSpace(report.Items[0].IDNotRecorded) == "" || calls != 2 {
			t.Errorf("failed sender %+v", report)
		}
		state, archive := recordPaths(cfg)
		assertMissing(t, state)
		assertMissing(t, archive)
	}
}

func TestAppendSyncRejectsInvalidPeerProtectionsBeforeListing(t *testing.T) {
	cfg, _ := libraryFixture(t)
	cfg.LibrarySync.Peer.SSHHost = "server"
	cfg.LibrarySync.Peer.UDLPath = "/opt/udl"
	cfg.LibrarySync.Peer.UDLConfig = "/etc/udl/peer.yaml"
	l := fixtureLibrary(t, cfg)
	putFile(t, cfg.LibrarySync.Root, trackName, "music")
	peer := l.peer.(sshFS)
	calls := 0
	peer.run = func(_ context.Context, args []string, _ io.Reader, out io.Writer) error {
		calls++
		cmd := args[len(args)-1]
		switch {
		case calls == 1 && strings.Contains(cmd, "ids --protected-only --expect-root "):
			_, err := io.WriteString(out, `{"version":1,"root":"/srv/music","paths":{"archive/file":{"provider_id":"123"}},"append_folders":[{"source":"archive","path":"archive","exact":true}],"archive_only":[],"unresolved":[]}`)
			return err
		default:
			t.Fatalf("unexpected peer command: %s", cmd)
			return nil
		}
	}
	l.peer = peer
	got, err := l.SyncAppendOnly(context.Background(), "", false)
	if err == nil || !strings.Contains(err.Error(), "protected path") || calls != 1 || len(got.Items) != 0 {
		t.Fatalf("calls=%d report=%+v err=%v", calls, got, err)
	}
}
