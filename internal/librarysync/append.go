package librarysync

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"time"
)

type TransferItem struct {
	SourceID      string `json:"source_id"`
	ProviderID    string `json:"provider_id,omitempty"`
	Direction     string `json:"direction"`
	Path          string `json:"path"`
	OtherPath     string `json:"other_path,omitempty"`
	Outcome       string `json:"outcome"`
	Receiver      string `json:"receiver,omitempty"`
	RecordedID    string `json:"recorded_id,omitempty"`
	WouldRecordID string `json:"would_record_id,omitempty"`
	IDNotRecorded string `json:"id_not_recorded,omitempty"`
	sum           string
}

type TransferReport struct {
	Copied         int            `json:"copied"`
	WouldCopy      int            `json:"would_copy"`
	AlreadyPresent int            `json:"already_present"`
	Renamed        int            `json:"renamed"`
	Collisions     int            `json:"collisions"`
	Unrecorded     int            `json:"unrecorded"`
	Items          []TransferItem `json:"items"`
	seen           map[transferPair]bool
}

const (
	outcomeCopy      = "copied"
	outcomeWouldCopy = "would_copy"
	outcomePresent   = "already_present"
	outcomeRename    = "renamed_elsewhere"
	outcomeCollision = "collision"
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
	if err := l.peer.Check(ctx); err != nil {
		return report, fmt.Errorf("access peer library: %w", err)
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

	recorder, err := l.recordPeer()
	if err != nil {
		return report, fmt.Errorf("cannot protect peer records: %w", err)
	}
	// Reserve peer paths before either inventory, even when a partial record
	// makes the per-source ID lookup fail.
	l, err = l.withPeerProtections(ctx, recorder)
	if err != nil {
		return report, err
	}
	handledFolders := make(map[string]bool)
	for _, folder := range l.folders {
		if sourceID != "" && folder.ID != sourceID || handledFolders[comparisonKey(folder.Path)] || ignoredPath(folder.Path) {
			continue
		}
		localIDs, localErr := AppendOnlyIDs(l.cfg, folder.ID)
		peerIDs, lookupErr := recorder.ids(ctx, folder.ID)
		// Also retain any additional protections observed during ID lookup.
		for name, mapping := range peerIDs {
			if mapping.Reason == "protected" {
				l.state[comparisonKey(name)] = true
			}
		}
		local, err := l.inventory(ctx, l.local, folder.Path, handledFolders)
		if err != nil {
			return report, fmt.Errorf("list local append-only source %q: %w", folder.ID, err)
		}
		peer, err := l.inventory(ctx, l.peer, folder.Path, handledFolders)
		if err != nil {
			return report, fmt.Errorf("list peer append-only source %q: %w", folder.ID, err)
		}
		start := len(report.Items)
		err = transferDirection(ctx, &report, local, peer, folder, localIDs, "local_to_peer", dryRun)
		if err == nil {
			err = transferDirection(ctx, &report, peer, local, folder, peerIDs, "peer_to_local", dryRun)
		}
		l.recordTransfers(ctx, &report, start, folder.ID, dryRun, recorder, sourceIDs{localIDs, localErr}, sourceIDs{peerIDs, lookupErr})
		if err != nil {
			return report, err
		}
		handledFolders[comparisonKey(folder.Path)] = true
	}
	return report, nil
}

type inventoryFile struct {
	File
	hash string
}

type inventory struct {
	fs     filesystem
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

func (i *inventory) hash(ctx context.Context, file *inventoryFile) (string, error) {
	if file.hash == "" {
		sum, err := i.fs.Hash(ctx, file.Path)
		if err != nil {
			return "", fmt.Errorf("hash %q: %w", file.Path, err)
		}
		file.hash = sum
	}
	return file.hash, nil
}

func transferDirection(ctx context.Context, report *TransferReport, from, to *inventory, folder appendFolder, ids map[string]ProviderMapping, direction string, dryRun bool) error {
	for _, file := range from.files {
		item := TransferItem{SourceID: folder.ID, Path: file.Path, Direction: direction, ProviderID: ids[file.Path].ProviderID}
		sum, err := from.hash(ctx, file)
		if err != nil {
			return err
		}
		if err := matchTransfer(ctx, to, file, sum, &item); err != nil {
			return err
		}
		item.sum = sum
		if item.Outcome == "" {
			item.Outcome = outcomeWouldCopy
			if !dryRun {
				if err := stageTransfer(ctx, from.fs, to.fs, folder.Path, file.Path, sum); err != nil {
					return fmt.Errorf("transfer %s %q: %w", direction, file.Path, err)
				}
				item.Outcome = outcomeCopy
			}
			to.add(file)
		}
		report.record(item)
	}
	return nil
}

func matchTransfer(ctx context.Context, to *inventory, file *inventoryFile, sum string, item *TransferItem) error {
	candidates := to.byName[comparisonKey(file.Path)]
	for _, other := range candidates {
		otherSum, err := to.hash(ctx, other)
		if err != nil {
			return err
		}
		if otherSum != sum {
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

	// Non-regular entries are absent from listings, but still occupy the name.
	current, err := to.fs.Stat(ctx, file.Path)
	if errors.Is(err, errNotRegular) || errors.Is(err, errSymlink) || current != nil {
		item.Outcome, item.OtherPath = outcomeCollision, file.Path
		return nil
	}
	if err != nil {
		return err
	}
	for _, other := range to.bySize[file.Size] {
		otherSum, err := to.hash(ctx, other)
		if err != nil {
			return err
		}
		if otherSum == sum {
			item.Outcome, item.OtherPath = outcomeRename, other.Path
			break
		}
	}
	return nil
}

func stageTransfer(ctx context.Context, from, to filesystem, folder, relative, sum string) (err error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	stage := path.Join(folder, fmt.Sprintf(".udl-stage-transfer-%x", random))
	if err := to.Mkdir(ctx, folder, true); err != nil {
		return err
	}
	if err := to.Mkdir(ctx, stage, false); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if cleanupErr := to.RemoveStage(cleanup, stage); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove transfer staging directory: %w", cleanupErr))
		}
	}()

	payload := path.Join(stage, "payload")
	reader, writer := io.Pipe()
	readDone := make(chan error, 1)
	go func() {
		err := from.Read(ctx, relative, writer)
		_ = writer.CloseWithError(err)
		readDone <- err
	}()
	writeErr := to.Write(ctx, payload, reader)
	_ = reader.Close()
	if err := errors.Join(writeErr, <-readDone); err != nil {
		return err
	}
	received, err := to.Hash(ctx, payload)
	if err != nil {
		return err
	}
	if received != sum {
		return fmt.Errorf("staged file failed SHA-256 verification")
	}
	if err := to.Mkdir(ctx, path.Dir(relative), true); err != nil {
		return err
	}
	return to.Link(ctx, payload, relative)
}
