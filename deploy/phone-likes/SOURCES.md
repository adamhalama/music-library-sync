# Additional phone sources

The owner-only Companion selector can run append-only SoundCloud sets and Spotify playlists backed by deemix. Recent Likes keeps its own service. Every transfer needs a current listing and an explicit selection. An all-present listing has no download button. Discovery fetches metadata only.

## Server

Use one private configuration per source. Set `version: 1`, one enabled source, a private `defaults.state_dir`, `defaults.archive_file: archive.txt`, a separate empty staging `target_dir`, and a separate `library_sync.root` with `publish_source` equal to the source ID. Use a simple state filename ending in `.spotify` for a `spotify-` playlist or `.scdl` for a set. Sets require `sync.append_only: true`, the scdl adapter and the original state and archive copied privately before initialization. Keep private set links in mode 0600 configuration files. Use the same canonical URL and source ID at both ends.

Install the current UDL and the root-owned `udl-sources-handoff` wrapper at the paths in the wrapper. Give the Companion service a private sources manifest as described in the Companion README and systemd credentials for Spotify, Deezer and the SoundCloud client ID. The SSH account needs noninteractive sudo for the wrapper. The wrapper only supports refresh, manifest and retrieval by ID and digest.

Seed each source once from its actual Mac history. Run the server command as the Companion service user with the JSON from the first command on standard input.

```sh
udl --config "$mac_config" library phone-history "$id"
udl --config "$server_config" library phone-handoff "$id" init
```

The Mac refresh adds exclusions. It cannot remove a prior ID. Keep the helper active and avoid concurrent manual downloads of the same source on two hosts. A disconnected server cannot see new Mac-only changes until the next refresh. Existing server recordings remain in the publication root.

## Mac

Install `sources_pull.py` next to `mac_pull.py`. Run `/usr/bin/python3 -IB /absolute/path/sources_pull.py --config /absolute/path/sources.json` periodically as the library owner. Use a private JSON file with `host`, `remoteCommand` (absolute wrapper path), `udl`, `udlConfig`, `stateDir`, `snapshotCommand` and `sources` (array of source IDs). Use the same private state directory as the Likes helper for the shared lock and stop marker. Use the existing library paths and state files, a managed Python environment, the analyser and a dedicated backup directory. Back up configuration and history before enabling. Verify an empty manifest and SSH host key first.

The helper verifies size and SHA-256 before a no-replace link, appends history under the source lock, then previews a new-only import. Rekordbox and RBxport must be closed for the write. UDL backs up the collection and analyses the new rows. Existing rows are preserved. A failed snapshot is retried without another import. The phone's Incoming Likes and verified inline player remain specific to Likes.

For an append-only set, an interrupted receiver keeps the existing `.append.lock` until it verifies the recording and completes the unfinished history line. Let the helper recover before retrying manual sync. Preserve the lock if recovery fails. The helper leaves locks created by manual sync alone.

If `import-stopped` exists, pause both helpers and inspect the named backup directory and collection before resuming. After an interrupted import or failed analysis, restore the matching pre-import backup with both apps closed before retrying incomplete work. Preserve the receiver state, history, receipts and audio. For an already completed import, check the collection and receiver progress before clearing the marker. Never force a replay by removing history or reinitializing the server ledger. A changed file or unexpected existing collection entry requires inspection.
