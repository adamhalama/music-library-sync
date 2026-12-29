package librarysync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/exitcode"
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
	p.cfg = cfg
	return p, nil
}

func (p recordPeer) runUDL(ctx context.Context, timeout time.Duration, subcmd string, in io.Reader, out *bytes.Buffer) error {
	cmd := shellQuote(p.settings.UDLPath) + " --config " + shellQuote(p.settings.UDLConfig) + " library " + subcmd
	callCtx, cancel := withSSHDeadline(ctx, timeout)
	defer cancel()
	return p.run(callCtx, append(sshBaseArgs(p.settings.SSHHost), cmd), in, out)
}

func (p recordPeer) command(ctx context.Context, timeout time.Duration, action, source string, in io.Reader, out *bytes.Buffer) error {
	subcmd := "append-only " + action
	if source == "" && action == "ids" {
		subcmd += " --protected-only --expect-root " + shellQuote(p.settings.Root)
	} else {
		subcmd += " --source " + shellQuote(source)
	}
	if action == "ids" {
		subcmd += " --json"
	}
	return p.runUDL(ctx, timeout, subcmd, in, out)
}

func decodeReply(out *bytes.Buffer, result any) error {
	decoder := json.NewDecoder(out)
	decoder.DisallowUnknownFields()
	if decoder.Decode(result) != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid peer JSON response")
	}
	return nil
}

// DecodeIDsResponse strictly validates the versioned policy handshake reply.
func DecodeIDsResponse(r io.Reader, protectedOnly bool) (IDsResponse, error) {
	const skewHint = "install the same udl build on both machines"
	type rawFolder struct {
		Source *string `json:"source"`
		Path   *string `json:"path"`
		Exact  *bool   `json:"exact"`
	}
	type rawResponse struct {
		Version       *int                        `json:"version"`
		Paths         *map[string]ProviderMapping `json:"paths"`
		AppendFolders *[]rawFolder                `json:"append_folders"`
		ArchiveOnly   *[]string                   `json:"archive_only"`
		Unresolved    *[]string                   `json:"unresolved"`
	}
	var raw rawResponse
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return IDsResponse{}, fmt.Errorf("invalid peer policy response (%v): %s", err, skewHint)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return IDsResponse{}, fmt.Errorf("trailing data in peer policy response: %s", skewHint)
	}
	if raw.Version == nil {
		return IDsResponse{}, fmt.Errorf("missing version in peer policy response: %s", skewHint)
	}
	if *raw.Version != PolicyVersion {
		return IDsResponse{}, fmt.Errorf("unsupported peer policy version %d (expected %d): %s", *raw.Version, PolicyVersion, skewHint)
	}
	if raw.Paths == nil || *raw.Paths == nil ||
		raw.AppendFolders == nil || *raw.AppendFolders == nil ||
		raw.ArchiveOnly == nil || *raw.ArchiveOnly == nil ||
		raw.Unresolved == nil || *raw.Unresolved == nil {
		return IDsResponse{}, fmt.Errorf("missing or null collection in peer policy response: %s", skewHint)
	}
	folders := make([]AppendFolderPolicy, 0, len(*raw.AppendFolders))
	seenFolderPaths := make(map[string]string, len(*raw.AppendFolders))
	for _, f := range *raw.AppendFolders {
		if f.Source == nil || *f.Source == "" || f.Path == nil || !validRelative(*f.Path) || f.Exact == nil {
			return IDsResponse{}, fmt.Errorf("invalid append_folders entry in peer policy response: %s", skewHint)
		}
		key := comparisonKey(*f.Path)
		if prev, dup := seenFolderPaths[key]; dup {
			return IDsResponse{}, fmt.Errorf("peer append-only sources %q and %q resolve to the same library folder %q", prev, *f.Source, *f.Path)
		}
		seenFolderPaths[key] = *f.Source
		folders = append(folders, AppendFolderPolicy{Source: *f.Source, Path: *f.Path, Exact: *f.Exact})
	}
	resp := IDsResponse{
		Version:       *raw.Version,
		Paths:         *raw.Paths,
		AppendFolders: folders,
		ArchiveOnly:   *raw.ArchiveOnly,
		Unresolved:    *raw.Unresolved,
	}
	if protectedOnly && (len(resp.ArchiveOnly) != 0 || len(resp.Unresolved) != 0) {
		return IDsResponse{}, fmt.Errorf("unexpected archive_only or unresolved entries in protected-only peer response: %s", skewHint)
	}
	seen := make(map[string]bool)
	for path, id := range resp.Paths {
		if !validRelative(path) || path == "." {
			return IDsResponse{}, errors.New("invalid peer ids path")
		}
		if id == (ProviderMapping{Reason: "protected"}) {
			continue
		}
		if protectedOnly {
			return IDsResponse{}, errors.New("invalid peer protected path response")
		}
		if id.ProviderID == "" && (id.Reason == "ambiguous" || id.Reason == "no id") && !id.Archived {
			continue
		}
		if !validProviderID(id.ProviderID) || id.Reason != "" || seen[id.ProviderID] {
			return IDsResponse{}, errors.New("invalid peer provider mapping")
		}
		seen[id.ProviderID] = true
	}
	for _, id := range resp.ArchiveOnly {
		if id == "" {
			return IDsResponse{}, fmt.Errorf("invalid empty archive_only ID in peer response: %s", skewHint)
		}
	}
	for _, id := range resp.Unresolved {
		if id == "" {
			return IDsResponse{}, fmt.Errorf("invalid empty unresolved ID in peer response: %s", skewHint)
		}
	}
	return resp, nil
}

func (p recordPeer) ids(ctx context.Context, source string) (IDsResponse, error) {
	if p.run == nil {
		if source == "" {
			return ProtectedRecordPaths(p.cfg, p.settings.Root)
		}
		return AppendOnlyIDs(p.cfg, source)
	}
	var out bytes.Buffer
	if err := p.command(ctx, sshSmallTimeout, "ids", source, nil, &out); err != nil {
		return IDsResponse{}, err
	}
	return DecodeIDsResponse(&out, source == "")
}

func (p recordPeer) record(ctx context.Context, source string, entries []RecordEntry, dry bool) ([]RecordResult, error) {
	if p.run == nil {
		return recordAppendOnly(ctx, p.cfg, source, entries, dry)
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
	err = p.command(ctx, sshSmallTimeout, action, source, bytes.NewReader(body), &out)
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

func (p recordPeer) receive(ctx context.Context, source string, req ReceiveRequest, body io.Reader) (RecordResult, error) {
	if p.run == nil {
		return ReceiveAppendOnly(ctx, p.cfg, source, req, body)
	}
	header, err := json.Marshal(req)
	if err != nil {
		return RecordResult{}, err
	}
	header = append(header, '\n')
	var out bytes.Buffer
	err = p.command(ctx, sshTransferTimeout, "receive", source, io.MultiReader(bytes.NewReader(header), body), &out)
	if err != nil {
		if isTransportError(err) {
			return RecordResult{}, err
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == exitcode.PartialSuccess {
			var res RecordResult
			if decodeReply(&out, &res) != nil || res.RelativePath != req.RelativePath || res.RecordedID != "" || res.WouldRecordID != "" || res.IDNotRecorded == "" {
				return RecordResult{}, errors.New("invalid peer receive response")
			}
			return res, nil
		}
		if strings.Contains(err.Error(), errCollision.Error()) {
			return RecordResult{}, fmt.Errorf("%w: %v", errCollision, err)
		}
		if strings.Contains(err.Error(), errRecordConflict.Error()) {
			return RecordResult{}, fmt.Errorf("%w: %v", errRecordConflict, err)
		}
		return RecordResult{}, err
	}
	var res RecordResult
	if decodeReply(&out, &res) != nil || res.RelativePath != req.RelativePath || res.WouldRecordID != "" || res.IDNotRecorded != "" || res.RecordedID == "" || res.RecordedID != req.ProviderID {
		return RecordResult{}, errors.New("invalid peer receive response")
	}
	return res, nil
}

func (p recordPeer) quarantine(ctx context.Context, entries []QuarantineEntry) ([]QuarantineResult, error) {
	if p.run == nil {
		return Quarantine(ctx, p.cfg, p.settings.Root, entries)
	}
	body, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	subcmd := "quarantine --expect-root " + shellQuote(p.settings.Root)
	err = p.runUDL(ctx, sshSmallTimeout, subcmd, bytes.NewReader(body), &out)
	if err != nil {
		if isTransportError(err) {
			return nil, err
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != exitcode.PartialSuccess {
			return nil, err
		}
	}
	var results []QuarantineResult
	if decodeReply(&out, &results) != nil || results == nil || len(results) != len(entries) {
		return nil, errors.New("invalid peer quarantine response")
	}
	failed := false
	for i, r := range results {
		if r.Path != entries[i].Path {
			return nil, fmt.Errorf("invalid peer quarantine result path %q", r.Path)
		}
		switch r.Status {
		case quarantineStatusQuarantined:
			if entries[i].Absent || r.Quarantine == "" || r.Error != "" {
				return nil, fmt.Errorf("invalid peer quarantine result for %q", r.Path)
			}
		case quarantineStatusAbsent:
			if !entries[i].Absent || r.Error != "" {
				return nil, fmt.Errorf("invalid peer quarantine result for %q", r.Path)
			}
		case quarantineStatusKept, quarantineStatusFailed:
			if r.Error == "" {
				return nil, fmt.Errorf("invalid peer quarantine error for %q", r.Path)
			}
			failed = true
		default:
			return nil, fmt.Errorf("invalid peer quarantine status %q for %q", r.Status, r.Path)
		}
	}
	if err != nil && !failed {
		return nil, err
	}
	return results, nil
}

func compareAppendFolders(local, peer []AppendFolderPolicy) error {
	type pair struct {
		source, path string
	}
	localSet := make(map[pair]bool, len(local))
	for _, f := range local {
		localSet[pair{f.Source, f.Path}] = true
	}
	peerSet := make(map[pair]bool, len(peer))
	for _, f := range peer {
		peerSet[pair{f.Source, f.Path}] = true
	}
	var localOnly, peerOnly []string
	for p := range localSet {
		if !peerSet[p] {
			localOnly = append(localOnly, fmt.Sprintf("%s=%q", p.source, p.path))
		}
	}
	for p := range peerSet {
		if !localSet[p] {
			peerOnly = append(peerOnly, fmt.Sprintf("%s=%q", p.source, p.path))
		}
	}
	if len(localOnly) == 0 && len(peerOnly) == 0 {
		return nil
	}
	sort.Strings(localOnly)
	sort.Strings(peerOnly)
	var parts []string
	if len(localOnly) > 0 {
		parts = append(parts, "local only: "+strings.Join(localOnly, ", "))
	}
	if len(peerOnly) > 0 {
		parts = append(parts, "peer only: "+strings.Join(peerOnly, ", "))
	}
	return fmt.Errorf("append-only folder policy mismatch (%s)", strings.Join(parts, "; "))
}

func (l *Library) withPeerPolicy(ctx context.Context) (*Library, recordPeer, error) {
	peer, err := l.recordPeer()
	if err != nil {
		return nil, peer, err
	}
	scoped, err := l.withPeerProtections(ctx, peer)
	if err != nil {
		return nil, peer, err
	}
	return scoped, peer, nil
}

func (l *Library) withPeerProtections(ctx context.Context, peer recordPeer) (*Library, error) {
	resp, err := peer.ids(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("read peer policy: %w", err)
	}
	if err := compareAppendFolders(l.appendFolderPolicies(), resp.AppendFolders); err != nil {
		return nil, err
	}
	scoped := *l
	scoped.state = maps.Clone(l.state)
	for name := range resp.Paths {
		scoped.state[comparisonKey(name)] = true
	}
	return &scoped, nil
}
