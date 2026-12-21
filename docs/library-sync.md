# Two-machine music library sync

```text
Mac $HOME/Music/downloaded  ←── Syncthing udl-music ──→  Linux /srv/udl-mirror/library
  append-only folders       ←── udl over SSH ────────→    Navidrome read-only bind mount
```

Each machine uses its own absolute root. For example, `sets/demo.mp3` maps to `$HOME/Music/downloaded/sets/demo.mp3` on the Mac and `/srv/udl-mirror/library/sets/demo.mp3` on the server. Syncthing shares one `sendreceive` folder with `ignoreDelete: true` and `ignorePerms: true` on both devices, a two-second filesystem watcher delay, and staggered versioning in `.stversions` for up to 30 days. Syncthing versions files replaced by a remote device. A local unlink through `udl library delete` bypasses versioning. [File versioning](https://docs.syncthing.net/users/versioning.html)

## UDL configuration

Run `udl library status`, `delete`, and `append-only sync` on the Mac with the Linux server as the SSH peer. The peer must provide GNU `realpath`, `find`, `sha256sum`, and `ln`. Use the `root` and `peer` settings below for the Mac. `ssh_host: ""` selects a local peer for a test.

Run the Navidrome scan command and timer on the server. Its `library_sync` block only needs `root` (set to `/srv/udl-mirror/library`), `syncthing`, and `navidrome`. Install a current UDL build on both machines. Configure the same SoundCloud sources on the server, with matching IDs, `sync.append_only: true`, the same relative `target_dir` under its own root and its own `defaults.state_dir` outside the library. Create the record directories on each machine before the first transfer.

```yaml
library_sync:
  root: ~/Music/downloaded
  peer:
    ssh_host: server
    root: /srv/udl-mirror/library
    udl_path: /usr/local/bin/udl
    udl_config: /etc/udl/config.yaml
  syncthing:
    folder_id: udl-music
    api_url: http://127.0.0.1:8384
    api_key_file: ~/.config/udl/syncthing-api-key  # or UDL_SYNCTHING_API_KEY
  navidrome:
    url: http://127.0.0.1:4533
    username: admin
    password_file: ~/.config/udl/navidrome-password  # or UDL_NAVIDROME_PASSWORD
    scan_lock: /srv/udl-mirror/.navidrome-scan.lock
    settle_seconds: 60
    scan_after_sync: false
```

Set the key and password files to mode `0600` and keep them outside the music root. Use key-only SSH with `BatchMode yes`, a pinned host key and the intended account. The account must have the access needed to compare, transfer and delete files under the peer root. The old rsync forced-command key is for the old mirror workflow. Use a separate SSH identity for the new commands. Bind Syncthing's GUI and REST API to `127.0.0.1` with a GUI password. Keep Rekordbox, UDL state/archive files, Navidrome's database and service credentials outside both roots.

The local `.stignore` excludes `.udl-*` anywhere, including staging paths and locks, plus `*.part`, `*.partial`, `*.tmp`, `*.ytdl`, `(?d).DS_Store` and `(?d)._*`. The `(?d)` prefix lets Syncthing clear that metadata when removing an otherwise empty directory. Every append-only source target has an anchored root-relative entry such as `/append-only-source`. Install the ignore file on both machines because Syncthing keeps it local. Only use `--replace-ignore` after reviewing the existing file and preserving a copy outside the music root. Update and check both devices whenever an append-only source is added. [Ignore patterns](https://docs.syncthing.net/users/ignoring.html)

### Compare, delete and recover

- `udl library status` lists files present on only one side, size mismatches in the regular share, case and Unicode variants, and Syncthing conflict copies. Exit `0` means no reported differences. Exit `5` means there are differences. A hand delete shows under the side that still has the file. Compare checksums separately to detect same-size byte differences.
- `udl library delete <path>...` shows the local and peer paths and asks `[y/N]`. It deletes each approved path where present on both machines using the SSH peer mapping. Use the same command after a hand delete to finish the deletion, or restore the file from the remaining side if the deletion was accidental. `--no-input` declines deletion.
- A `.sync-conflict-*` file preserves one of two concurrent edits. Compare both copies and keep the desired version. Use `udl library delete` on the unwanted copy. Recover a previous remote replacement from `.stversions` using the Syncthing GUI if needed.
- `udl library append-only sync` copies missing append-only files both ways. It verifies SHA-256 before publishing with a no-clobber hard link. Name and content collisions leave existing files intact.

### Append-only recovery and downloader records

A track missing on one machine is copied back from the surviving copy at the next append-only sync. `udl library delete` refuses append-only tracks with no override. This version has no deliberate exclusions. Resolve reported collisions or renamed copies before expecting a missing path to refill.

Append-only sync requires the peer’s configuration. For SSH, set both `library_sync.peer.udl_path` and `library_sync.peer.udl_config` to literal absolute paths on the server. Each field supplies a single path with no command arguments. With an empty `ssh_host`, the test backend loads `udl_config` as a second local config and runs the same steps in-process.

The sender looks up the exact relative path in its SoundCloud state. Only a one-to-one pairing of path and provider ID qualifies. UDL never guesses from filenames or tags. The receiver takes its own downloader source lock, verifies the published file under its append-only folder and checks its SHA-256 again. Every existing state row for that ID must resolve to the exact received path, and no other ID may claim it. If a row conflicts or cannot be resolved, UDL keeps the copy, leaves both records unchanged for that ID and reports `id_not_recorded`. Otherwise it appends the ID with the receiver's absolute path to its state, then appends the ID to its yt-dlp archive. It skips IDs already present in each file independently. No machine writes the other machine's records directly.

The hidden SSH commands `udl --config <peer-config> library append-only ids --source <id> --json` and `udl --config <peer-config> library append-only record --source <id>` read only the peer's configuration. The first returns the peer's path mappings. The second reads a JSON array of `relative_path`, `sha256` and `provider_id` entries on standard input and returns a JSON result for each. For a dry run, the hidden `check-record` command reads the same manifest and checks the receiver’s records without creating a source lock or requiring the file to exist. Before either direction of an append-only sync, UDL runs `ids --protected-only --expect-root <peer-root> --json`. The peer verifies that its configured library and the transfer root refer to the same directory before returning its state, archive and lock paths, including missing symlink targets, without reading record contents. If the peer configuration or protected paths are unavailable, sync stops before copying any file. Status and delete use the same check when peer UDL is configured. The server needs no reverse SSH connection.

Use `--dry-run` on sync to preview copies and IDs without writing. Text and JSON identify the receiver and show `recorded_id`, `would_record_id` or `id_not_recorded` with a reason. Exit `5` signals a collision, renamed copy or incomplete recording. If ID lookup fails after the protected paths are known, only unprotected files can be copied. An ambiguous or absent ID, failed peer command, invalid reply, busy source lock, failed verification, record inside the library or missing final newline can prevent recording. UDL leaves the published file in place, skips busy sources without waiting and never automatically retries an uncertain write. After correcting the cause, rerun sync. Identical files already present on both machines can repair missing state or archive entries without another copy.

### Navidrome

Mount `/srv/udl-mirror/library` read-only at the Mac's **absolute** path inside the Navidrome container. Fill `MAC_LIBRARY_PATH` with the expanded Mac root in the Compose environment. Set the same path for Navidrome's music folder so the CDJ companion can match the paths it already knows. Keep the existing data volume and put the following keys into the existing service definition.

```yaml
volumes:
  - /srv/udl-mirror/library:${MAC_LIBRARY_PATH}:ro
environment:
  ND_MUSICFOLDER: ${MAC_LIBRARY_PATH}
  ND_SCANNER_SCHEDULE: "0"
  ND_SCANNER_WATCHERWAIT: "0"
  ND_SUBSONIC_DEFAULTREPORTREALPATH: "true"
```

`udl library scan --wait-settled --if-changed` takes a shared `flock` at `library_sync.navidrome.scan_lock`, outside the root. It waits for the Syncthing folder to be idle and unchanged for `settle_seconds`, with no file changing inside any `.udl-*` staging directory under the root (downloads, append-only runs, promotions and transfers), then scans if the Syncthing sequence or the file count, total size, or newest modification time in the configured append-only folders has changed. It waits for Navidrome's scan to finish before saving the marker. A server `udl sync` can request a scan after publishing with `scan_after_sync: true`. Give either trigger the same lock path. [Navidrome options](https://www.navidrome.org/docs/usage/configuration/options/)

## Cutover

Run in order. In the examples, `server` is the Linux SSH alias, `apt` is assumed for package installation on Linux, and the Syncthing service runs as the library account. Fill in the device IDs and actual state and Rekordbox directories. On the Mac, take each resolved root-relative path from the `Append-only folders` line in `udl library status` (`append_only_folders` in JSON). Pass the same path to both devices, repeating `--append-only` for each entry with both scripts. The scripts reject symlink aliases and folders that do not exist yet, so create an empty append-only folder (`mkdir`, with the exact spelling, on both machines) before configuring Syncthing. If a source uses the entire library root, give it a dedicated subfolder before configuring Syncthing. If there are no append-only folders, omit those arguments.

### 1. Retire the one-way writer

The old Navidrome remote build runs `udl navidrome push` from a LaunchAgent every 15 minutes and at load. A successful `udl sync` can also call the mirror push. The push uses rsync `--delete-delay` and can remove server-only tracks. Retire both paths before enabling Syncthing. Pause any other scheduled UDL sync jobs while reconciling and cutting over.

Find the jobs and read their exact `Label`, `ProgramArguments`, and config paths with `plutil -p`. Use the push job's exact file and label in the commands.

```sh
launchctl list | grep -i navidrome
ls "$HOME/Library/LaunchAgents" | grep -i navidrome
plutil -p "$HOME/Library/LaunchAgents/$push_plist"
plutil -p "$HOME/Library/LaunchAgents/$export_plist"
retired="$HOME/Library/RetiredLaunchAgents"
mkdir -p "$retired"
launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/$push_plist" &&
  mv -i "$HOME/Library/LaunchAgents/$push_plist" "$retired/" &&
  ! launchctl print "gui/$(id -u)/$push_label"
pgrep -fl 'udl.*navidrome push|rsync.*delete-delay'
```

Confirm the push job is absent and no push process remains. The old hook runs for a successful, non-dry sync when the standalone Navidrome feature config has top-level `enabled: true` and `mode: remote`. `internal/app/navidrome_postsync.go` gates the hook on sync success. `internal/navidrome/manager.go` checks `enabled` and chooses `SyncMirror` in remote mode. Set `enabled: false` in the old config used by normal sync jobs, or remove `enabled: true` from all applicable layers. The old default is `enabled: false`. Check `--navidrome-config` and `UDL_NAVIDROME_CONFIG` first. They select an explicit file. Otherwise the old build merges `$XDG_CONFIG_HOME/udl/navidrome.yaml` (default `$HOME/.config/udl/navidrome.yaml`) with `udl.navidrome.yaml` in its working directory.

```sh
old_navidrome_config="${XDG_CONFIG_HOME:-$HOME/.config}/udl/navidrome.yaml"
# If the old job used an explicit file, set old_navidrome_config to it instead.
cp -p "$old_navidrome_config" "$retired/navidrome.yaml.before-library-sync"
"${EDITOR:-vi}" "$old_navidrome_config"
grep -E '^(enabled|mode):' "$old_navidrome_config"
```

**Keep the weekly database export running.** Retire the push job and its post-sync hook first, regardless of backup readiness. The weekly export is the off-server copy of Navidrome stars, plays and playlists, and it is a separate job from music sync. Leave its schedule in place and keep it on its current binary and config until its replacement passes. If that binary is the one you are about to replace, first copy it to a separate path and point the export job at that copy, with its remote-mode config outside the music root and its arguments limited to `navidrome export-db`. Check its last exit status and the age of its newest copy now: a failing export means there is no recent off-server copy, so fix that before the cutover.

Current udl includes the replacement, `udl navidrome export-db --ssh-target <alias> --out <dir>` with `udl navidrome status --out <dir>`. [Off-server Navidrome backups](navidrome-backup.md) describes setup, monitoring and recovery. Switch the weekly job to it only after all of the following, and with separate rollout approval:

1. At least one copy made by current udl is stored off the server, and `udl navidrome status` passes for it.
2. SQLite `PRAGMA integrity_check` returns `ok` on a scratch copy of it.
3. The recovery rehearsal in that guide succeeds.

Until then, skip this step and keep the old weekly export running. Switching means changing the job's `ProgramArguments` to the current udl export command, not booting out the job. Keep earlier copies separately, and do not delete the job's plist.

Replace the ordinary Mac binary and update any jobs that used a different binary path. Install the same build at `/usr/local/bin/udl` on the server for the supplied scan unit. Build from this checkout, which has no legacy push hook. A dry run is a smoke check. The legacy build also skipped the hook during dry runs, so check the binary path and the source of the build as well.

```sh
type -a udl
# Set udl_install to the exact ordinary executable path identified above.
stage=$(mktemp -d)
go build -o "$stage/udl" ./cmd/udl && "$stage/udl" library status --help &&
  install -m 755 "$stage/udl" "$udl_install"
rm -rf "$stage"
command -v udl
udl library status --help
udl --config "$HOME/.config/udl/config.yaml" sync --dry-run
```

### 2. Compare the seed trees

Add `library_sync` on both machines, test key-only SSH, and compare the trees before enabling Syncthing. Use the existing server mirror as a seed after both checks agree. The initial Syncthing scan hashes the whole library on each machine, so allow time and disk space for the index and retained versions.

```sh
ssh -o BatchMode=yes server 'test -d /srv/udl-mirror/library'
udl library status
shasum -a 256 "$HOME/Music/downloaded/sets/sample.mp3"
ssh -o BatchMode=yes server 'sha256sum /srv/udl-mirror/library/sets/sample.mp3'
```

Repeat checksum comparisons for a sample across source folders. If status exits `5` or checksums differ, reconcile each difference while the old push is disabled. Preview unequal append-only folders with `udl library append-only sync --dry-run`, then use the append-only command to bring over missing files. Repeat `udl library status` and require exit `0` before proceeding.

### 3. Configure the paused Syncthing folder on both devices

The scripts target Syncthing v2.0.15 and require Bash, Python 3 and `jq`. Install Syncthing and confirm the version on each machine. For another Linux distribution, use its package manager or install the targeted release from Syncthing. The generated default GUI binds to `127.0.0.1:8384`. Set credentials before starting the service and verify the listen address afterward. For an existing service, stop it before using `generate` or set the GUI credentials in its settings. Keep the same Syncthing home when running CLI commands. [Syncthing CLI](https://docs.syncthing.net/users/syncthing.html) · [Folder settings](https://docs.syncthing.net/users/config.html) · [Ignore deletes](https://docs.syncthing.net/advanced/folder-ignoredelete.html)

```sh
# Mac
brew install syncthing jq
# Linux
sudo apt install syncthing jq python3
# Both, as the library account. Run the password commands in Bash.
syncthing --version
read -r -s -p 'Syncthing GUI password: ' syncthing_password
printf '\n'
test -n "$syncthing_password" &&
  printf '%s\n' "$syncthing_password" | syncthing generate --gui-user admin --gui-password -
unset syncthing_password
# Mac
brew services start syncthing
# Linux
systemctl --user enable --now syncthing.service
# Both
syncthing cli config gui dump-json | jq -e '.address == "127.0.0.1:8384" and (.user | length > 0) and (.password | length > 0)'
syncthing cli show system | jq -r .myID
```

If the package lacks a user unit or `syncthing --version` lacks the v2 CLI shown here, install v2.0.15 with the package or release instructions before continuing. Use the peer device ID printed on the other machine. `--peer-address tcp://server:22000` can be used on the Mac if the peer has a reachable fixed address. Run the following separately from the checkout on each machine, with the local root and protected path arguments set for that machine.

```sh
# Mac
root="$HOME/Music/downloaded"
# Linux
root=/srv/udl-mirror/library
# Both. Use the value in UDL defaults.state_dir for state_dir, and the actual
# Rekordbox directory or a designated external directory if unused.
./deploy/syncthing/configure-folder.sh --root "$root" --peer-device "$peer_id" \
  --state-dir "$state_dir" --rekordbox-dir "$rekordbox_dir" --append-only "$append_relative" &&
./deploy/syncthing/check-folder.sh --append-only "$append_relative" &&
test "$(syncthing cli config folders udl-music paused get)" = true
```

Verify both sets of checks pass before running the following on either machine. The checker verifies the exact local ignore file against the template and the supplied append-only paths. For a nondefault Syncthing home, pass `--home` to both scripts and to the CLI. For an explicitly addressed GUI/API, the checker accepts `--api-key-file` and `--gui-address`.

```sh
syncthing cli config folders udl-music paused set false
syncthing cli config folders udl-music ignore-delete get
syncthing cli show connections
```

Watch both localhost GUIs until their initial scans finish and the folder reports `Up to Date`. Confirm `ignoreDelete` prints `true` on both and `udl library status` still exits `0`. If a fresh Syncthing installation created a default share, remove that share in settings. Keep `udl-music` as the only shared music folder.

### 4. Enable the scan timer and append-only agent

Apply the Navidrome mount and scanner settings above in the server's Compose project. Check the effective mount and scanner environment, then test one guarded scan. The supplied systemd service is a user unit for the dedicated library account, so it reads that account's UDL config and uses its root access. The timer checks every two minutes. Run `sudo loginctl enable-linger "$(id -un)"` as that account if its user manager must run while logged out.

```sh
docker compose up -d navidrome
docker inspect "$(docker compose ps -q navidrome)" --format '{{range .Mounts}}{{println .Source .Destination .RW}}{{end}}'
docker compose exec -T navidrome printenv ND_MUSICFOLDER ND_SCANNER_SCHEDULE ND_SCANNER_WATCHERWAIT
udl library scan --wait-settled --if-changed
mkdir -p "$HOME/.config/systemd/user"
install -m 644 deploy/server/systemd/udl-library-scan.{service,timer} "$HOME/.config/systemd/user/"
systemctl --user daemon-reload
systemctl --user enable --now udl-library-scan.timer
systemctl --user list-timers udl-library-scan.timer
```

On the Mac, change the example LaunchAgent label to one you own. Render the template with the absolute UDL executable, config, and log paths. `plistlib` handles XML escaping. The agent runs at load and every 15 minutes.

```sh
label=com.example.udl.append-only-sync  # change before installing
udl_bin=$(command -v udl)
udl_config="$HOME/.config/udl/config.yaml"
log_dir="$HOME/Library/Logs/udl"
plist="$HOME/Library/LaunchAgents/$label.plist"
mkdir -p "$log_dir" "$(dirname "$plist")"
python3 - "$label" "$udl_bin" "$udl_config" "$log_dir" "$plist" <<'PY'
import plistlib
import sys

label, udl, config, logs, output = sys.argv[1:]
with open('deploy/macos/append-only-sync.plist.template', 'rb') as template:
    job = plistlib.load(template)
job['Label'] = label
job['ProgramArguments'][0] = udl
job['ProgramArguments'][2] = config
for key in ('StandardOutPath', 'StandardErrorPath'):
    job[key] = job[key].replace('__LOG_DIR__', logs)
with open(output, 'xb') as destination:
    plistlib.dump(job, destination)
PY
plutil -lint "$plist" && launchctl bootstrap "gui/$(id -u)" "$plist"
launchctl print "gui/$(id -u)/$label"
```

### 5. Smoke-test on both machines

Pick an expendable MP3. Run this from an interactive shell on the Mac. It reserves a new test directory on both machines, verifies replication in both directions, and then demonstrates that a hand delete keeps the peer copy. Confirm the final UDL delete when prompted.

```sh
(
set -e
mac_root="$HOME/Music/downloaded"
mac_test=$(mktemp -d "$mac_root/udl-smoke-XXXXXXXX")
server_root=/srv/udl-mirror/library
server_test="$server_root/${mac_test##*/}"
remote() { ssh -o BatchMode=yes server "$@"; }
wait_for() {
  attempts=30
  until "$@"; do
    attempts=$((attempts - 1))
    [ "$attempts" -gt 0 ] || return 1
    sleep 2
  done
}
remote "mkdir '$server_test'"
cp "$mac_root/sets/sample.mp3" "$mac_test/from-mac.mp3"
wait_for remote "test -f '$server_test/from-mac.mp3'"
mac_hash=$(shasum -a 256 "$mac_test/from-mac.mp3")
server_hash=$(remote "sha256sum '$server_test/from-mac.mp3'")
test "${mac_hash%% *}" = "${server_hash%% *}"
remote "cp '$server_root/sets/sample.mp3' '$server_test/from-server.mp3'"
wait_for test -f "$mac_test/from-server.mp3"
server_hash=$(remote "sha256sum '$server_test/from-server.mp3'")
mac_hash=$(shasum -a 256 "$mac_test/from-server.mp3")
test "${mac_hash%% *}" = "${server_hash%% *}"
udl library status
rm "$mac_test/from-mac.mp3"
status_code=0
udl library status || status_code=$?
test "$status_code" -eq 5
remote "test -f '$server_test/from-mac.mp3'"
udl library delete "$mac_test/from-mac.mp3" "$mac_test/from-server.mp3"
udl library status
rmdir "$mac_test"
remote "rmdir '$server_test'"
)
```

The hand-delete status should list `from-mac.mp3` under the peer-only files. The final status should exit `0`. Check the scan timer's log after a scan cycle with `journalctl --user -u udl-library-scan.service -n 25`.

### 6. Roll back

Pause Syncthing on **both** devices, stop the server timer and any in-flight scan service, and boot out the Mac append-only job. Keep existing files, `.stversions` and independent state. Keep the legacy push disabled while the Syncthing folder exists, including when paused. A future unpause could share a tree whose server-only tracks were removed by the old push.

```sh
# Both
syncthing cli config folders udl-music paused set true
test "$(syncthing cli config folders udl-music paused get)" = true
# Linux
systemctl --user disable --now udl-library-scan.timer
systemctl --user stop udl-library-scan.service
systemctl --user is-active udl-library-scan.timer udl-library-scan.service
# Mac
launchctl bootout "gui/$(id -u)" "$plist"
! launchctl print "gui/$(id -u)/$label"
```

## Limitations

Each machine keeps its own download state. `ignoreDelete` can leave Syncthing showing an out-of-sync state after a one-sided delete until the trees converge. A delete racing with an edit can leave a conflict copy. Case-only macOS renames can need a temporary intermediate name in the regular share. Append-only paths must retain their existing names.

The opt-in test `scripts/library-sync/two-folder-test.sh` downloads a pinned Syncthing release, checks its SHA-256 against the release checksum list, and uses throwaway local roots. It needs Go, Python 3, Bash, `curl`, `jq`, and `shasum`. Set `SYNCTHING_VERSION` to test another release.

## Choose tracks before downloading

For a dedicated Spotify playlist or SoundCloud Likes source, run
`udl --config /absolute/config.yaml library discover <source-id>`. Each line
of stdout is a JSON event. A `row` gives the original one-based position,
provider ID as a string, title, artist, duration in milliseconds and status.
Only the first `new` occurrence of an ID is selectable. The phone selection
flow marks tracks over 20 minutes as `long` on both services. Exactly 20
minutes is eligible. A missing duration is zero. Existing tracks are
`present`, later occurrences are `repeat`, and unresolved tracks are
`unknown`. Discovery reads metadata without downloading, tagging or scanning.
SoundCloud requires a track-only listing and an independent count. A liked
set invalidates discovery even if the total matches.

Wait for a `complete` event with the matching row count and a successful exit.
After the user confirms, run
`udl --config /absolute/config.yaml library publish <source-id> --selection-stdin`
and send one JSON object with the opaque `revision` from that event and a
nonempty `ids` array of unique selected strings. Close stdin. The worker
rechecks the complete listing under the source lock before transferring
anything. Fetch again if the revision changed.

Each selected ID emits `starting` and `finished` progress events on stderr.
Between them, `downloading` events report `bytes` as the observed size of
a single staged audio file, including any tags already written. On macOS
and Linux the worker samples every 250 ms for up to 2,400 ticks and once
at downloader exit. Ambiguous files and sidecars contribute no samples.
A stall produces no new sample. A fast transfer may have just one.
The worker omits `totalBytes` until the verified size agrees with the
measurement. A `finished` outcome is `success`, `failed`, `skipped` or
`present`. Spotify finishes staging before the batch is published, so only
the final stdout result establishes publication and playback. It retains all
original positions for the selected IDs, including repeats.

The caller keeps source-specific choices and persistent skips. Omitting an
ID never deletes a recording. The separate `library publish <source-id>`
command without the flag processes the entire source. Never use it as a
fallback for a selection.

To retry playback after an interrupted or failed scan, fetch metadata again.
Run `udl --config /absolute/config.yaml library retry-playback <source-id>`
with the same stdin format, selecting only `present` IDs. The worker requires
a verified publication record and checks the exact destination bytes before
scanning. It never downloads, tags or installs files. A track whose publication
was interrupted before its state row committed can still appear as `new`.
Selecting it for publication recovers a matching linked file without another
download.

For SoundCloud Likes, the private verified publication record alongside state
(`<state-file>.verified.json`) stores an `order` array of known SoundCloud IDs
in newest-first feed order. The worker derives relative order only from a
complete verified Likes listing after selection validation, never from download
completion, `.scdl` append order, dates or numeric IDs. The `.scdl` state file
remains authoritative for committed tracks; `order` is not evidence of success
and may include an in-flight intent alongside `files` until it commits or is
cleared, so readers filter `order` by `.scdl` for committed Likes. Previously
ordered IDs absent from the current listing remain in a stable tail preserving
their prior relative order, while legacy recorded IDs that have never been
observed in a verified listing stay omitted from `order` until observed.
Discovery, playback retries, stale selections and invalid listings never write
the record, and malformed `order` values are rejected.

### Save approved Likes for a Rekordbox import

Add `--save-approval` to a SoundCloud Likes selection to keep a private record
of what was approved:

```sh
udl --config /absolute/config.yaml library publish soundcloud-likes --selection-stdin --save-approval
```

After the selection matches the complete verified listing, and before any
transfer, the worker writes
`<state-file>.<digest>.approval.json` in the state directory. It holds the
source URL, library root, revision, the whole feed in its original order, and
the approved IDs with their positions. IDs that later fail to download are
included. The worker emits
`{"digest":"...","sourceId":"soundcloud-likes","type":"approval"}` on stderr
before the progress events. The stdout result does not change.

The file has mode `0600` and its name contains its digest. The worker reuses an
identical file, syncing it to disk again, and refuses any other entry at that
path, including a symlink. If it cannot save the approval, it transfers nothing.
Without the flag no approval is written, and a later selection cannot recreate
an earlier one.

If the source has no `.scdl` state or `.verified.json` record yet, the worker
also creates empty ones with the approval, tied to the same URL and library.
Dates can then be reserved even if every transfer fails. Existing files are not
changed.

Copy three files to the machine that runs Rekordbox, over a connection you
trust such as SSH:

1. The approval, to any private folder outside the music library.
2. The worker's `.scdl` state file, to the `state_file` path of the
   `soundcloud-likes` source there.
3. The `.verified.json` file beside it, to the same folder. Copy it after the
   `.scdl` file so that it covers every committed row.

Use a dedicated configuration there, with its own `state_dir` and the folder that
receives the worker's files as `target_dir`. Do not copy over the state of a
source that this machine downloads itself, because that would lose its download
history.

Copy files 2 and 3 again whenever new tracks arrive. Then follow
[Import approved Likes at reserved dates](../readme.md#import-approved-likes-at-reserved-dates).

The digest identifies a batch and detects damage. It does not prove who made the
file: anyone who can write to these private folders can create a valid one.
Protecting the copy is the job of the connection and the folder permissions.
