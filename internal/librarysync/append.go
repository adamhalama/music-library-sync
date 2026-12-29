package librarysync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
)

type TransferItem struct {
	SourceID      string `json:"source_id"`
	ProviderID    string `json:"provider_id,omitempty"`
	Direction     string `json:"direction,omitempty"`
	Path          string `json:"path"`
	OtherPath     string `json:"other_path,omitempty"`
	Outcome       string `json:"outcome"`
	Receiver      string `json:"receiver,omitempty"`
	RecordedID    string `json:"recorded_id,omitempty"`
	WouldRecordID string `json:"would_record_id,omitempty"`
	IDNotRecorded string `json:"id_not_recorded,omitempty"`
	Error         string `json:"error,omitempty"`
	sum           string
}

type TransferReport struct {
	Copied          int            `json:"copied"`
	WouldCopy       int            `json:"would_copy"`
	AlreadyPresent  int            `json:"already_present"`
	Renamed         int            `json:"renamed"`
	Collisions      int            `json:"collisions"`
	Unrecorded      int            `json:"unrecorded"`
	RecordConflicts int            `json:"record_conflicts"`
	Failed          int            `json:"failed"`
	Unmapped        int            `json:"unmapped"`
	Items           []TransferItem `json:"items"`
	seen            map[transferPair]bool
}

const (
	outcomeCopy           = "copied"
	outcomeWouldCopy      = "would_copy"
	outcomePresent        = "already_present"
	outcomeRename         = "renamed_elsewhere"
	outcomeCollision      = "collision"
	outcomeRecordConflict = "record_conflict"
	outcomeFailed         = "failed"
	outcomeUnmapped       = "unmapped"
)

type transferPair struct {
	local, peer, outcome string
}

func (r *TransferReport) record(item TransferItem) {
	if item.OtherPath != "" {
		pair := transferPair{item.Path, item.OtherPath, item.Outcome}
		if item.Direction == "peer_to_local" {
			pair.local, pair.peer = pair.peer, pair.local
		}
		if r.seen[pair] {
			return
		}
		if r.seen == nil {
			r.seen = make(map[transferPair]bool)
		}
		r.seen[pair] = true
	} else if item.Outcome == outcomeFailed {
		pair := transferPair{item.Path, item.Path, outcomeFailed}
		if r.seen[pair] {
			return
		}
		if r.seen == nil {
			r.seen = make(map[transferPair]bool)
		}
		r.seen[pair] = true
	}
	switch item.Outcome {
	case outcomeCopy:
		r.Copied++
	case outcomeWouldCopy:
		r.WouldCopy++
	case outcomePresent:
		r.AlreadyPresent++
		item.OtherPath = ""
	case outcomeRename:
		r.Renamed++
	case outcomeCollision:
		r.Collisions++
	case outcomeRecordConflict:
		r.RecordConflicts++
	case outcomeFailed:
		r.Failed++
	case outcomeUnmapped:
		r.Unmapped++
	}
	r.Items = append(r.Items, item)
}

func (l *Library) HasAppendSource(sourceID string) bool {
	for _, folder := range l.folders {
		if folder.ID == sourceID {
			return true
		}
	}
	return false
}

func (l *Library) SyncAppendOnly(ctx context.Context, sourceID string, dryRun bool) (TransferReport, error) {
	var report TransferReport
	if err := l.local.Check(ctx); err != nil {
		return report, err
	}
	root, err := os.Open(l.root)
	if err != nil {
		return report, err
	}
	defer root.Close()
	locked, err := tryLock(root)
	if err != nil {
		return report, err
	}
	if !locked {
		return report, fmt.Errorf("another append-only sync holds the library lock")
	}

	scoped, recorder, err := l.withPeerPolicy(ctx)
	if err != nil {
		return report, fmt.Errorf("cannot protect peer records: %w", err)
	}
	if err := scoped.peer.Check(ctx); err != nil {
		return report, fmt.Errorf("access peer library: %w", err)
	}

	var sourceErrs []error
	handledFolders := make(map[string]bool)
	for _, folder := range scoped.folders {
		if sourceID != "" && folder.ID != sourceID || handledFolders[comparisonKey(folder.Path)] || ignoredPath(folder.Path) {
			continue
		}
		localResp, localErr := AppendOnlyIDs(scoped.cfg, folder.ID)
		peerResp, peerErr := recorder.ids(ctx, folder.ID)
		if isTransportError(peerErr) {
			return report, peerErr
		}
		for name, mapping := range peerResp.Paths {
			if mapping.Reason == "protected" {
				scoped.state[comparisonKey(name)] = true
			}
		}

		local, err := scoped.inventory(ctx, scoped.local, folder.Path, handledFolders)
		if err != nil {
			if isTransportError(err) {
				return report, err
			}
			sourceErrs = append(sourceErrs, fmt.Errorf("list local append-only source %q: %w", folder.ID, err))
			handledFolders[comparisonKey(folder.Path)] = true
			continue
		}
		peer, err := scoped.inventory(ctx, scoped.peer, folder.Path, handledFolders)
		if err != nil {
			if isTransportError(err) {
				return report, err
			}
			sourceErrs = append(sourceErrs, fmt.Errorf("list peer append-only source %q: %w", folder.ID, err))
			handledFolders[comparisonKey(folder.Path)] = true
			continue
		}

		if err := local.hashAll(ctx); err != nil {
			if isTransportError(err) {
				return report, err
			}
			sourceErrs = append(sourceErrs, fmt.Errorf("hash local append-only source %q: %w", folder.ID, err))
			handledFolders[comparisonKey(folder.Path)] = true
			continue
		}
		if err := peer.hashAll(ctx); err != nil {
			if isTransportError(err) {
				return report, err
			}
			sourceErrs = append(sourceErrs, fmt.Errorf("hash peer append-only source %q: %w", folder.ID, err))
			handledFolders[comparisonKey(folder.Path)] = true
			continue
		}

		localIDs := sourceIDs{resp: localResp, err: localErr}
		peerIDs := sourceIDs{resp: peerResp, err: peerErr}

		start := len(report.Items)
		err = scoped.transferDirection(ctx, &report, local, peer, folder, localIDs, peerIDs, "local_to_peer", "peer", dryRun, func(ctx context.Context, req ReceiveRequest, body io.Reader) (RecordResult, error) {
			return recorder.receive(ctx, folder.ID, req, body)
		})
		if err != nil {
			return report, err
		}
		err = scoped.transferDirection(ctx, &report, peer, local, folder, peerIDs, localIDs, "peer_to_local", "local", dryRun, func(ctx context.Context, req ReceiveRequest, body io.Reader) (RecordResult, error) {
			return ReceiveAppendOnly(ctx, scoped.cfg, folder.ID, req, body)
		})
		if err != nil {
			return report, err
		}
		if err := scoped.recordTransfers(ctx, &report, start, folder.ID, dryRun, recorder, localIDs, peerIDs); err != nil {
			return report, err
		}
		handledFolders[comparisonKey(folder.Path)] = true
	}
	return report, errors.Join(sourceErrs...)
}

type inventoryFile struct {
	File
	hash    string
	hashErr error
}

type inventory struct {
	fs     filesystem
	all    []*inventoryFile
	files  []*inventoryFile
	byName map[string][]*inventoryFile
	bySize map[int64][]*inventoryFile
}

func (l *Library) inventory(ctx context.Context, fs filesystem, folder string, handledFolders map[string]bool) (*inventory, error) {
	files, err := fs.List(ctx, folder)
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	inv := &inventory{fs: fs, byName: make(map[string][]*inventoryFile), bySize: make(map[int64][]*inventoryFile)}
filesLoop:
	for _, file := range files {
		// Neither a file nor its parent directories may occupy a record
		// target or block a directory needed by a missing record.
		for reserved := range l.state {
			if containsPath(reserved, file.Path) || containsPath(file.Path, reserved) {
				continue filesLoop
			}
		}
		handled := false
		for previous := range handledFolders {
			if containsPath(previous, file.Path) {
				handled = true
				break
			}
		}
		entry := &inventoryFile{File: file}
		inv.all = append(inv.all, entry)
		inv.add(entry)
		if !handled {
			inv.files = append(inv.files, entry)
		}
	}
	return inv, nil
}

func (i *inventory) add(file *inventoryFile) {
	key := comparisonKey(file.Path)
	i.byName[key] = append(i.byName[key], file)
	i.bySize[file.Size] = append(i.bySize[file.Size], file)
}

func (i *inventory) hashAll(ctx context.Context) error {
	if len(i.all) == 0 {
		return nil
	}
	paths := make([]string, len(i.all))
	for idx, f := range i.all {
		paths[idx] = f.Path
	}
	hashes, errs, err := i.fs.HashMany(ctx, paths)
	if err != nil {
		return err
	}
	for _, f := range i.all {
		if sum, ok := hashes[f.Path]; ok {
			f.hash = sum
		} else if ferr, ok := errs[f.Path]; ok {
			f.hashErr = ferr
		} else {
			f.hashErr = fmt.Errorf("missing SHA-256 for %q", f.Path)
		}
	}
	return nil
}

type receiveFunc func(ctx context.Context, req ReceiveRequest, body io.Reader) (RecordResult, error)

func (l *Library) transferDirection(ctx context.Context, report *TransferReport, from, to *inventory, folder appendFolder, senderIDs, receiverIDs sourceIDs, direction, receiverSide string, dryRun bool, receive receiveFunc) error {
	for _, file := range from.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := TransferItem{
			SourceID:   folder.ID,
			Path:       file.Path,
			Direction:  direction,
			ProviderID: senderIDs.resp.Paths[file.Path].ProviderID,
		}
		if file.hashErr != nil {
			item.Outcome = outcomeFailed
			item.Error = file.hashErr.Error()
			report.record(item)
			continue
		}
		item.sum = file.hash
		if err := matchTransfer(to, file, &item); err != nil {
			return err
		}
		if item.Outcome != "" {
			report.record(item)
			continue
		}

		// File needs to be uploaded. Check pre-upload record conflicts from the
		// already-fetched ID maps before touching the destination.
		if reason := checkUploadRecordConflict(file.Path, senderIDs, receiverIDs); reason != "" {
			item.Outcome = outcomeRecordConflict
			item.Receiver = receiverSide
			item.Error = reason
			report.record(item)
			continue
		}

		// Non-regular entries are absent from listings, but still occupy the name.
		current, statErr := to.fs.Stat(ctx, file.Path)
		if isTransportError(statErr) {
			return statErr
		}
		if errors.Is(statErr, errNotRegular) || errors.Is(statErr, errSymlink) || current != nil {
			item.Outcome, item.OtherPath = outcomeCollision, file.Path
			report.record(item)
			continue
		}
		if statErr != nil {
			item.Outcome = outcomeFailed
			item.Error = statErr.Error()
			report.record(item)
			continue
		}

		item.Receiver = receiverSide
		if dryRun {
			item.Outcome = outcomeWouldCopy
			to.add(file)
			report.record(item)
			continue
		}

		req := ReceiveRequest{
			RelativePath: file.Path,
			SHA256:       file.hash,
			Size:         file.Size,
			ProviderID:   item.ProviderID,
		}
		res, copyErr := streamToReceive(ctx, from.fs, req, receive)
		if isTransportError(copyErr) {
			return copyErr
		}
		switch {
		case copyErr == nil:
			item.Outcome = outcomeCopy
			item.RecordedID = res.RecordedID
			item.IDNotRecorded = res.IDNotRecorded
			to.add(file)
		case errors.Is(copyErr, errCollision):
			item.Outcome = outcomeCollision
			item.OtherPath = file.Path
		case errors.Is(copyErr, errRecordConflict):
			item.Outcome = outcomeRecordConflict
			item.Error = copyErr.Error()
		default:
			item.Outcome = outcomeFailed
			item.Error = copyErr.Error()
		}
		report.record(item)
	}
	return nil
}

func matchTransfer(to *inventory, file *inventoryFile, item *TransferItem) error {
	candidates := to.byName[comparisonKey(file.Path)]
	for _, other := range candidates {
		if other.hashErr != nil {
			item.Outcome = outcomeFailed
			item.Error = other.hashErr.Error()
			return nil
		}
		if other.hash != file.hash {
			item.Outcome, item.OtherPath = outcomeCollision, other.Path
			return nil
		}
		if other.Path == file.Path || item.Outcome == "" {
			item.Outcome, item.OtherPath = outcomeRename, other.Path
			if other.Path == file.Path {
				item.Outcome = outcomePresent
			}
		}
	}
	if item.Outcome != "" {
		return nil
	}
	var sameSizeErr error
	for _, other := range to.bySize[file.Size] {
		if other.hashErr != nil {
			if sameSizeErr == nil {
				sameSizeErr = other.hashErr
			}
			continue
		}
		if other.hash == file.hash {
			item.Outcome, item.OtherPath = outcomeRename, other.Path
			return nil
		}
	}
	if sameSizeErr != nil {
		item.Outcome = outcomeFailed
		item.Error = sameSizeErr.Error()
	}
	return nil
}

func checkUploadRecordConflict(relPath string, senderIDs, receiverIDs sourceIDs) string {
	if senderIDs.err != nil {
		return fmt.Sprintf("sender ID lookup failed: %v", senderIDs.err)
	}
	if receiverIDs.err != nil {
		return fmt.Sprintf("receiver ID lookup failed: %v", receiverIDs.err)
	}
	senderMap := senderIDs.resp.Paths[relPath]
	if senderMap.Reason != "" {
		return fmt.Sprintf("sender mapping is %s", senderMap.Reason)
	}
	key := comparisonKey(relPath)
	if senderMap.ProviderID == "" {
		if len(senderIDs.resp.Unresolved) > 0 {
			return "sender has unresolved state rows"
		}
		if len(receiverIDs.resp.Unresolved) > 0 {
			return "receiver has unresolved state rows"
		}
		for recPath, recMap := range receiverIDs.resp.Paths {
			if recMap.Reason == "protected" {
				continue
			}
			if comparisonKey(recPath) == key {
				return "conflict: destination path already owned on receiver"
			}
		}
		return ""
	}
	id := senderMap.ProviderID
	if slices.Contains(senderIDs.resp.Unresolved, id) {
		return "conflict: ID has unresolved row on sender"
	}
	if slices.Contains(receiverIDs.resp.Unresolved, id) {
		return "conflict: ID has unresolved row on receiver"
	}
	for recPath, recMap := range receiverIDs.resp.Paths {
		if recMap.Reason == "protected" {
			continue
		}
		if comparisonKey(recPath) == key {
			if recMap.Reason != "" {
				return fmt.Sprintf("conflict: destination path has %s mapping on receiver", recMap.Reason)
			}
			if recMap.ProviderID != id {
				return "conflict: destination path claimed by another ID on receiver"
			}
			if recPath != relPath {
				return "conflict: destination path spelling differs on receiver"
			}
		}
		if recMap.ProviderID == id && recPath != relPath {
			return "conflict: ID already recorded for another path on receiver"
		}
	}
	return ""
}

func streamToReceive(ctx context.Context, from filesystem, req ReceiveRequest, receive receiveFunc) (RecordResult, error) {
	reader, writer := io.Pipe()
	readDone := make(chan error, 1)
	go func() {
		err := from.Read(ctx, req.RelativePath, writer)
		_ = writer.CloseWithError(err)
		readDone <- err
	}()
	res, recvErr := receive(ctx, req, reader)
	_ = reader.Close()
	readErr := <-readDone
	if isTransportError(readErr) {
		return RecordResult{}, readErr
	}
	if isTransportError(recvErr) {
		return RecordResult{}, recvErr
	}
	if recvErr != nil {
		return RecordResult{}, recvErr
	}
	if readErr != nil {
		return RecordResult{}, readErr
	}
	return res, nil
}
