package cli

import (
	"encoding/json"
	"fmt"

	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
)

func printRekordboxApplyJSON(app *AppContext, prune *playlistsync.BackupPruneResult, payload map[string]any) {
	if prune != nil {
		payload["backup_prune"] = prune
	}
	_ = json.NewEncoder(app.IO.Out).Encode(payload)
}

func printBackupPrune(app *AppContext, prune *playlistsync.BackupPruneResult) {
	if prune == nil {
		return
	}
	fmt.Fprintln(app.IO.Out, backupPruneSummary(prune))
	for _, deleted := range prune.Deleted {
		fmt.Fprintf(app.IO.Out, "Removed old backup: %s (%s)\n", deleted.Path, backupSpaceFreed(deleted.BytesFreed))
	}
	for _, warning := range prune.Warnings {
		fmt.Fprintf(app.IO.ErrOut, "WARN: %s\n", warning)
	}
}

func backupPruneSummary(prune *playlistsync.BackupPruneResult) string {
	switch {
	case len(prune.Deleted) > 0:
		return fmt.Sprintf("Old backups: removed %d (%s)", len(prune.Deleted), backupSpaceFreed(prune.BytesFreed))
	case len(prune.Warnings) > 0:
		return "Old backups: no folders removed"
	default:
		return fmt.Sprintf("Old backups: none to remove (%d kept)", prune.Kept)
	}
}

func backupSpaceFreed(bytes *int64) string {
	if bytes == nil {
		return "space freed unknown"
	}
	if *bytes < 1024 {
		return fmt.Sprintf("%d B freed", *bytes)
	}
	size := float64(*bytes)
	for _, unit := range []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"} {
		size /= 1024
		if size < 1024 {
			return fmt.Sprintf("%.1f %s freed", size, unit)
		}
	}
	return fmt.Sprintf("%d B freed", *bytes)
}
