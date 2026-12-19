package librarysync

import (
	"context"
	"slices"
)

type sourceIDs struct {
	ids map[string]ProviderMapping
	err error
}

type recordBatch struct {
	entries []RecordEntry
	indexes []int
}

// A matching pair appears in both inventories. Count it once, then use the
// pre-transfer snapshots to repair only the side missing a record.
func (l *Library) recordTransfers(ctx context.Context, report *TransferReport, start int, source string, dry bool, peer recordPeer, localIDs, peerIDs sourceIDs) {
	var localBatch, peerBatch recordBatch
	queue := func(i int, toPeer bool) {
		item := &report.Items[i]
		sender, receiver, batch := peerIDs, localIDs, &localBatch
		item.Direction, item.Receiver = "peer_to_local", "local"
		if toPeer {
			sender, receiver, batch = localIDs, peerIDs, &peerBatch
			item.Direction, item.Receiver = "local_to_peer", "peer"
		}
		mapping := sender.ids[item.Path]
		existing := receiver.ids[item.Path]
		item.ProviderID = mapping.ProviderID
		switch {
		case peerIDs.err != nil:
			item.IDNotRecorded = peerIDs.err.Error()
		case localIDs.err != nil:
			item.IDNotRecorded = localIDs.err.Error()
		case mapping.Reason != "":
			item.IDNotRecorded = mapping.Reason
		case mapping.ProviderID == "":
			item.IDNotRecorded = "no id"
		case dry && (existing.Reason != "" || existing.ProviderID != "" && existing.ProviderID != mapping.ProviderID):
			item.IDNotRecorded = "ambiguous"
		case dry:
			item.WouldRecordID = mapping.ProviderID
		default:
			batch.entries = append(batch.entries, RecordEntry{item.Path, item.sum, mapping.ProviderID})
			batch.indexes = append(batch.indexes, i)
		}
	}
	for i, end := start, len(report.Items); i < end; i++ {
		item := &report.Items[i]
		switch item.Outcome {
		case outcomeCopy, outcomeWouldCopy:
			queue(i, item.Direction == "local_to_peer")
		case outcomePresent:
			a, b := localIDs.ids[item.Path], peerIDs.ids[item.Path]
			switch {
			case peerIDs.err != nil:
				queue(i, false)
			case localIDs.err != nil:
				queue(i, true)
			case a.Reason == "ambiguous" || b.Reason == "ambiguous" || a.ProviderID != "" && b.ProviderID != "" && a.ProviderID != b.ProviderID:
				item.Receiver, item.IDNotRecorded = "both", "ambiguous"
			case a.ProviderID == "":
				queue(i, false)
			case b.ProviderID == "":
				queue(i, true)
			case !a.Archived && !b.Archived:
				report.Items = append(report.Items, *item)
				queue(i, false)
				queue(len(report.Items)-1, true)
			case !a.Archived:
				queue(i, false)
			case !b.Archived:
				queue(i, true)
			}
		}
	}
	if len(localBatch.entries) > 0 {
		localBatch.apply(report, RecordAppendOnly(l.cfg, source, localBatch.entries), nil)
	}
	if len(peerBatch.entries) > 0 {
		results, err := peer.record(ctx, source, peerBatch.entries)
		peerBatch.apply(report, results, err)
	}
	// Keep clean reruns compact even for large libraries.
	remaining := slices.DeleteFunc(report.Items[start:], func(item TransferItem) bool {
		return item.Outcome == outcomePresent && item.Receiver == ""
	})
	report.Items = report.Items[:start+len(remaining)]
	for _, item := range report.Items[start:] {
		if item.IDNotRecorded != "" {
			report.Unrecorded++
		}
	}
}

func (b recordBatch) apply(report *TransferReport, results []RecordResult, err error) {
	for j, i := range b.indexes {
		item := &report.Items[i]
		if err != nil {
			item.IDNotRecorded = err.Error()
			continue
		}
		item.RecordedID, item.IDNotRecorded = results[j].RecordedID, results[j].IDNotRecorded
	}
}
