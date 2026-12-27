# Mac helper for recent Likes

`mac_pull.py` copies verified Likes from the server to one folder on the Mac and
imports them into Rekordbox with `udl rekordbox import-likes`. It makes one pass
and exits. launchd starts the next pass. It needs Python 3.9 or later and no
packages.

## Set up

1. Create the two folders. Both must be yours alone, contain no links in their
   path and be spelled as on disk. Use the `target` folder for nothing else.

   ```bash
   mkdir -m 700 "$HOME/Music/Likes" "$HOME/.local/state/udl-likes"
   ```

2. Write a separate `udl` configuration for this import. Its `soundcloud-likes`
   source needs `adapter: {kind: scdl}`, the same `url`, an absolute `target_dir`
   equal to `target`, and a `state_file` outside that folder. Do not point it at
   the state file of an existing Likes download. To set the Rekordbox folder,
   backup folder or Python, put `udl.rekordbox.yaml` beside it. The helper runs
   `udl` from that folder.
3. Install `udl-rbl-analyse` beside `udl`.
4. Add the server to `~/.ssh/config` with a key that needs no prompt, and connect
   once by hand to save its host key. The helper never accepts a new one.
5. Save the helper's configuration and run `chmod 600` on it:

   ```json
   {
     "host": "music-server",
     "remoteCommand": "/usr/local/libexec/udl-likes-handoff",
     "url": "https://soundcloud.com/example/likes",
     "library": "/srv/music/likes",
     "target": "/Users/example/Music/Likes",
     "stateDir": "/Users/example/.local/state/udl-likes",
     "udl": "/Users/example/.local/bin/udl",
     "udlConfig": "/Users/example/.config/udl-likes/udl.yaml",
     "snapshotCommand": "/Users/example/.local/bin/snapshot-library"
   }
   ```

   Every key is required except `snapshotCommand`, which runs without arguments.
   `library` is the server's folder.
6. Run a pass by hand, then install the launchd job:

   ```bash
   python3 mac_pull.py --config /Users/example/.config/udl-likes/mac.json
   ```

   ```xml
   <?xml version="1.0" encoding="UTF-8"?>
   <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
   <plist version="1.0">
   <dict>
       <key>Label</key>
       <string>com.example.udl.phone-likes</string>
       <key>ProgramArguments</key>
       <array>
           <string>/usr/bin/python3</string>
           <string>/Users/example/.local/libexec/mac_pull.py</string>
           <string>--config</string>
           <string>/Users/example/.config/udl-likes/mac.json</string>
       </array>
       <key>StartInterval</key>
       <integer>900</integer>
       <key>StandardOutPath</key>
       <string>/Users/example/Library/Logs/udl-phone-likes.log</string>
       <key>StandardErrorPath</key>
       <string>/Users/example/Library/Logs/udl-phone-likes.err.log</string>
   </dict>
   </plist>
   ```

## Server command

The helper runs `ssh <host> sudo -n <remoteCommand>` with one of these arguments.
`remoteCommand` must be a fixed program that chooses its own configuration, and
sudo should allow the SSH user nothing else.

| Arguments | Input | Output |
| --- | --- | --- |
| `manifest` | none | The JSON manifest |
| `file <id> <sha256>` | none | The file's bytes and nothing else |
| `ack` | `{"version":1,"items":[...]}` | Ignored |

A refused import includes `blocked: true` until an import succeeds. An `ack` item has `soundcloudId`, `sha256`, `size` and the absolute Mac `path`.
It also has `contentKey` once the track is in Rekordbox. Only items that changed
since the last successful `ack` are sent. A repeat is possible, so the server
must accept it. After losing `state.json`, the helper can send an item without
the `contentKey` it sent before; the server must keep the known key.

## What a pass does

1. Reads the manifest. Later manifests may append batches, add files and add a
   missing `window`. Any other change to a known batch or file is refused.
2. Copies new files under a temporary name, checks size, SHA-256 and the ID in
   the name, reads the file again, then links it to its final name. An existing
   file is never replaced. One that already matches is accepted.
3. Sends `ack` for the received files. If that fails, nothing is imported yet.
4. Writes `recent-manifest.json` with the files that match on this Mac. A Like
   without a file stays in its batch, so `udl` reserves its date.
5. Previews the import and checks that `udl` would write to `target`. If there is
   work, it checks the space for a backup and runs the import with `--analyse`.
6. Saves the receipts, sends `ack` with each `contentKey`, then runs
   `snapshotCommand`.

Copies and backups must leave 2 GiB free. With nothing new, a pass only reads the
manifest. Once a track is imported, the helper no longer checks or restores its
file, so you can retag or delete it. The helper never reads or writes the
download history of other sources.

## When something fails

The exit code is 0 for success or when another pass is running, 1 for a problem
in the pass and 2 for an invalid configuration. The next pass retries failed
copies, `ack`s and snapshots. These cases differ:

- **Rekordbox or RBxport is open:** `udl` refuses the import. Every pass tries
  again until both are closed.
- **The import fails after its backup:** the next try is a day later, because
  each one makes a full backup. To try sooner, set `importAfter` to `0` in
  `state.json`.
- **The analysis is unfinished:** the tracks stay imported and acknowledged. The
  analysis is tried again after a day, three times in all.
- **`import-stopped` appears in `stateDir`:** the analysis could not undo a
  change. Restore the Rekordbox backup named in that file, then delete the file.
  Copies continue in the meantime.
- **A name is taken or a copy changed before its import:** move that file out of
  `target`. The next pass copies it again.

The import has no time limit, because stopping it halfway is worse than waiting.
Do not delete `state.json` to clear an error. It records which files have
arrived.

## Test

The tests use a fake `ssh`, `udl` and snapshot command:

```bash
python3 deploy/phone-likes/mac_pull_test.py
```
