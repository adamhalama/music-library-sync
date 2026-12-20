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
	ssh.run = func(_ context.Context, args []string, in io.Reader, out io.Writer) error {
		calls++
		if len(args) != 5 || !reflect.DeepEqual(args[:4], []string{"-o", "BatchMode=yes", "server", "--"}) {
			t.Fatalf("ssh: %q", args)
		}
		const prefix = `'/opt/a '"'"'quoted'"'"' tool/udl' --config '/srv/it'"'"'s $(false)/config.yaml' library append-only `
		if args[4] == prefix+"ids --protected-only --expect-root '/srv/music library' --json" && in == nil {
			return json.NewEncoder(out).Encode(map[string]ProviderMapping{"metadata": {Reason: "protected"}})
		}
		if in == nil {
			if args[4] != prefix+"ids --source 'archive' --json" {
				t.Fatal(args[4])
			}
			return json.NewEncoder(out).Encode(map[string]ProviderMapping{trackName: {ProviderID: "123"}})
		}
		if args[4] == prefix+"check-record --source 'archive'" {
			return json.NewEncoder(out).Encode([]RecordResult{{RelativePath: trackName, WouldRecordID: "123"}})
		}
		if args[4] != prefix+"record --source 'archive'" {
			t.Fatal(args[4])
		}
		var entries []RecordEntry
		if err := json.NewDecoder(in).Decode(&entries); err != nil || !reflect.DeepEqual(entries, []RecordEntry{trackEntry()}) {
			t.Fatalf("stdin: %+v %v", entries, err)
		}
		return json.NewEncoder(out).Encode([]RecordResult{{RelativePath: trackName, RecordedID: "123"}})
	}
	l.peer = ssh
	peer, err := l.recordPeer()
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := l.withPeerRecords(context.Background())
	if err != nil || !scoped.protected("metadata") {
		t.Fatalf("protected paths %v", err)
	}
	ids, err := peer.ids(context.Background(), "archive")
	if err != nil || ids[trackName].ProviderID != "123" {
		t.Fatalf("ids: %v %v", ids, err)
	}
	preview, err := peer.record(context.Background(), "archive", []RecordEntry{trackEntry()}, true)
	if err != nil || len(preview) != 1 || preview[0].WouldRecordID != "123" || preview[0].RecordedID != "" {
		t.Fatalf("preview: %v %v", preview, err)
	}
	results, err := peer.record(context.Background(), "archive", []RecordEntry{trackEntry()}, false)
	if err != nil || len(results) != 1 || results[0].RecordedID != "123" || calls != 4 {
		t.Fatalf("result: %v %v calls %d", results, err, calls)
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
		report := TransferReport{Items: []TransferItem{{Path: trackName, Direction: "local_to_peer", Outcome: outcomeCopy, sum: trackEntry().SHA256}}}
		l.recordTransfers(context.Background(), &report, 0, "archive", false, p, sourceIDs{ids: map[string]ProviderMapping{trackName: {ProviderID: "123"}}}, sourceIDs{})
		if report.Unrecorded != 1 || report.Items[0].IDNotRecorded == "" || calls != 1 {
			t.Errorf("%q %+v calls %d", response, report, calls)
		}
		_, err := p.ids(context.Background(), "archive")
		if err == nil || calls != 2 {
			t.Errorf("%q ids error %v calls %d", response, err, calls)
		}
		report = TransferReport{Items: []TransferItem{{Path: trackName, Direction: "peer_to_local", Outcome: outcomeCopy}}}
		l.recordTransfers(context.Background(), &report, 0, "archive", false, p, sourceIDs{}, sourceIDs{err: err})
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
		switch {
		case calls == 1 && strings.Contains(args[4], "true"):
			return nil // Peer root check.
		case calls == 2 && strings.Contains(args[4], "ids --protected-only --expect-root "):
			_, err := io.WriteString(out, `{"archive/file":{"provider_id":"123"}}`)
			return err
		default:
			t.Fatalf("unexpected peer command: %s", args[4])
			return nil
		}
	}
	l.peer = peer
	got, err := l.SyncAppendOnly(context.Background(), "", false)
	if err == nil || !strings.Contains(err.Error(), "protected path") || calls != 2 || len(got.Items) != 0 {
		t.Fatalf("calls=%d report=%+v err=%v", calls, got, err)
	}
}
