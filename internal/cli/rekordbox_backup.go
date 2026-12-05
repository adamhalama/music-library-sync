package cli

import (
	"encoding/json"
	"fmt"

	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
)

func printRekordboxWriteJSON(app *AppContext, payload map[string]any, prune *playlistsync.BackupPruneResult) {
	if prune != nil {
		payload["backup_prune"] = prune
	}
	_ = json.NewEncoder(app.IO.Out).Encode(payload)
}

func printRekordboxBackup(app *AppContext, path string, prune *playlistsync.BackupPruneResult) {
	fmt.Fprintf(app.IO.Out, "Backup written: %s\n", path)
	if prune == nil {
		return
	}
	if len(prune.Deleted) == 0 {
		fmt.Fprintln(app.IO.Out, backupPruneSummary(*prune))
	}
	for _, backup := range prune.Deleted {
		fmt.Fprintf(app.IO.Out, "Old backup removed: %s (%s)\n", backup.Path, backupSizeLabel(backup.BytesFreed))
	}
	for _, warning := range prune.Warnings {
		fmt.Fprintf(app.IO.ErrOut, "WARN: %s\n", warning)
	}
}

func backupPruneSummary(prune playlistsync.BackupPruneResult) string {
	if len(prune.Warnings) > 0 {
		return fmt.Sprintf("Old backups: cleanup incomplete (%d removed, %d warnings)", len(prune.Deleted), len(prune.Warnings))
	}
	if len(prune.Deleted) == 0 {
		return fmt.Sprintf("Old backups: none to remove (%d kept)", prune.Kept)
	}
	return fmt.Sprintf("Old backups: %d removed, %d kept", len(prune.Deleted), prune.Kept)
}

func backupSizeLabel(bytes *int64) string {
	if bytes == nil {
		return "size unknown"
	}
	if *bytes < 1024 {
		return fmt.Sprintf("%d B", *bytes)
	}
	size := float64(*bytes)
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	unit := 0
	for size >= 1024 && unit < len(units)-1 {
		size /= 1024
		unit++
	}
	return fmt.Sprintf("%.1f %s", size, units[unit])
}
