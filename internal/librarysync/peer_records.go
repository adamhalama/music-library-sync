package librarysync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"

	"github.com/jaa/update-downloads/internal/exitcode"

	"github.com/jaa/update-downloads/internal/config"
)

// A local peer uses its own explicit config. Never substitute this machine's
// defaults when a peer config is missing.
type recordPeer struct {
	settings config.LibraryPeer
	cfg      config.Config
	run      sshRunner
}

var errPeerNotConfigured = errors.New("peer receiver not configured")

func (l *Library) recordPeer() (recordPeer, error) {
	p := recordPeer{settings: l.settings.Peer}
	if p.settings.UDLConfig == "" || p.settings.SSHHost != "" && p.settings.UDLPath == "" {
		return p, errPeerNotConfigured
	}
	if p.settings.SSHHost != "" {
		ssh, ok := l.peer.(sshFS)
		if !ok {
			return p, errors.New("peer SSH runner unavailable")
		}
		p.run = ssh.run
		return p, nil
	}
	cfg, err := config.LoadSingleFile(p.settings.UDLConfig)
	if err != nil {
		return p, err
	}
	settings, err := config.ResolveLibrarySync(cfg)
	if err != nil {
		return p, err
	}
	actual, err := os.Stat(settings.Root)
	if err != nil {
		return p, err
	}
	expected, err := os.Stat(p.settings.Root)
	if err != nil || !os.SameFile(expected, actual) {
		return p, errors.New("peer config library root mismatch")
	}
	p.cfg = cfg
	return p, nil
}

func (p recordPeer) command(ctx context.Context, action, source string, in io.Reader, out *bytes.Buffer) error {
	cmd := shellQuote(p.settings.UDLPath) + " --config " + shellQuote(p.settings.UDLConfig) + " library append-only " + action
	if source == "" && action == "ids" {
		cmd += " --protected-only"
	} else {
		cmd += " --source " + shellQuote(source)
	}
	if action == "ids" {
		cmd += " --json"
	}
	return p.run(ctx, []string{"-o", "BatchMode=yes", p.settings.SSHHost, "--", cmd}, in, out)
}

func decodeReply(out *bytes.Buffer, result any) error {
	decoder := json.NewDecoder(out)
	decoder.DisallowUnknownFields()
	if decoder.Decode(result) != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid peer JSON response")
	}
	return nil
}

func (p recordPeer) ids(ctx context.Context, source string) (map[string]ProviderMapping, error) {
	if p.run == nil {
		if source == "" {
			return ProtectedRecordPaths(p.cfg)
		}
		return AppendOnlyIDs(p.cfg, source)
	}
	var out bytes.Buffer
	if err := p.command(ctx, "ids", source, nil, &out); err != nil {
		return nil, err
	}
	var ids map[string]ProviderMapping
	if err := decodeReply(&out, &ids); err != nil || ids == nil {
		return nil, errors.New("invalid peer ids response")
	}
	seen := map[string]bool{}
	for path, id := range ids {
		if !validRelative(path) || path == "." {
			return nil, errors.New("invalid peer ids path")
		}
		if id == (ProviderMapping{Reason: "protected"}) {
			continue
		}
		if source == "" {
			return nil, errors.New("invalid peer protected path response")
		}
		if id.ProviderID == "" && (id.Reason == "ambiguous" || id.Reason == "no id") && !id.Archived {
			continue
		}
		if !validProviderID(id.ProviderID) || id.Reason != "" || seen[id.ProviderID] {
			return nil, errors.New("invalid peer provider mapping")
		}
		seen[id.ProviderID] = true
	}
	return ids, nil
}

func (p recordPeer) record(ctx context.Context, source string, entries []RecordEntry, dry bool) ([]RecordResult, error) {
	if p.run == nil {
		return recordAppendOnly(p.cfg, source, entries, dry), nil
	}
	body, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	action := "record"
	if dry {
		action = "check-record"
	}
	err = p.command(ctx, action, source, bytes.NewReader(body), &out)
	// The plumbing returns per-entry details even for partial success.
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != exitcode.PartialSuccess) {
		return nil, err
	}
	var results []RecordResult
	if decodeReply(&out, &results) != nil || len(results) != len(entries) {
		return nil, errors.New("invalid peer record response")
	}
	failed := false
	for i, r := range results {
		id, unexpected := r.RecordedID, r.WouldRecordID
		if dry {
			id, unexpected = r.WouldRecordID, r.RecordedID
		}
		if r.RelativePath != entries[i].RelativePath || unexpected != "" || (id == "") == (r.IDNotRecorded == "") || id != "" && id != entries[i].ProviderID {
			return nil, fmt.Errorf("invalid peer record result for %q", entries[i].RelativePath)
		}
		failed = failed || r.IDNotRecorded != ""
	}
	if err != nil && !failed {
		return nil, err
	}
	return results, nil
}

func (l *Library) withPeerRecords(ctx context.Context) (*Library, error) {
	peer, err := l.recordPeer()
	if errors.Is(err, errPeerNotConfigured) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	return l.withPeerProtections(ctx, peer)
}

func (l *Library) withPeerProtections(ctx context.Context, peer recordPeer) (*Library, error) {
	names, err := peer.ids(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("read peer protected paths: %w", err)
	}
	scoped := *l
	scoped.state = maps.Clone(l.state)
	for name := range names {
		scoped.state[comparisonKey(name)] = true
	}
	return &scoped, nil
}
