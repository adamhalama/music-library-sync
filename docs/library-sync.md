# Two-machine music library sync

```text
Mac $HOME/Music/downloaded  ←── Syncthing udl-music ──→  Linux /srv/udl-mirror/library
  append-only folders       ←── udl over SSH ────────→    Navidrome read-only bind mount
```

Each machine uses its own absolute root. For example, `sets/demo.mp3` maps to `$HOME/Music/downloaded/sets/demo.mp3` on the Mac and `/srv/udl-mirror/library/sets/demo.mp3` on the server. Syncthing shares one `sendreceive` folder with `ignoreDelete: true` and `ignorePerms: true` on both devices, a two-second filesystem watcher delay, and staggered versioning in `.stversions` for up to 30 days. Syncthing versions files replaced by a remote device. `udl library delete` moves files to a private quarantine folder instead of unlinking them. [File versioning](https://docs.syncthing.net/users/versioning.html)

## UDL configuration

Run `udl library status`, `delete` and `append-only sync` on the Mac, with the Linux server as the SSH peer. The commands need the same udl build on both machines and stop with an upgrade message when the builds disagree. Over SSH, udl reads the peer with GNU `realpath`, `find`, `xargs` and `sha256sum`. Every change on the peer is made by the peer's own udl, under its own configuration and locks.

### One library account on the server

Use one dedicated login account for everything that touches the mirror. The examples call it `library`, with the home directory `/srv/library`:

| Item | Value |
| --- | --- |
| Owner of `/srv/udl-mirror/library` | `library` |
| Syncthing, the scan timer and the SSH peer commands | run as `library` |
| Executable | `/usr/local/bin/udl`, owned by root |
| Configuration | `/srv/library/.config/udl/config.yaml`, read by the scan timer from the account's home **and** set as `peer.udl_config` |
| `defaults.state_dir` | private to `library`, outside the mirror |

The [Linux server package](linux-server.md) is a separate scratch downloader. It has its own `udl` system user without a login shell, `/opt/udl/bin/udl`, `/etc/udl/config.yaml` and `/srv/udl-scratch`. Do not point the peer or the scan timer at any of those, and do not give that user access to the mirror.

New files and folders that udl creates in the library take their permissions from the library root: a `0755` root gives `0644` files, a `0750` root gives `0640`. Syncthing uses its own umask. For a root that is not world-readable, the group that Navidrome runs with must own the existing folders, with the setgid bit so new folders inherit it. Check read access as described in [Enable scanning](#4-enable-scanning-and-the-append-only-agent).

### Sources on both machines

List every append-only SoundCloud source in **both** configurations with the same ID, `sync.append_only: true` and the same `target_dir` relative to each root. Give each source its own folder. Use the exact on-disk spelling, without symlinks. udl compares the two lists before it reads or changes anything and refuses to continue if they differ.

Set `enabled: false` on the machine that must not download a source. The folder stays protected and its records still work. Let only one machine download each source: two downloads of the same track can differ in bytes, and udl then keeps both and reports a collision on every run.

Keep state, archive and lock files outside the library root. Create the record directories on each machine before the first transfer.

```yaml
library_sync:
  root: ~/Music/downloaded
  peer:
    ssh_host: server
    root: /srv/udl-mirror/library
    udl_path: /usr/local/bin/udl
    udl_config: /srv/library/.config/udl/config.yaml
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

Set the key and password files to mode `0600` and keep them outside the music root. Use key-only SSH with `BatchMode yes`, a pinned host key and the intended account. Log in as the library account. The old rsync forced-command key is for the old mirror workflow. Use a separate SSH identity for the new commands. Bind Syncthing's GUI and REST API to `127.0.0.1` with a GUI password. Keep Rekordbox, UDL state/archive files, Navidrome's database and service credentials outside both roots.

The local `.stignore` excludes `.udl-*` anywhere, including staging paths, locks and the delete quarantine, plus `*.part`, `*.partial`, `*.tmp`, `*.ytdl`, `(?d).DS_Store` and `(?d)._*`. The `(?d)` prefix lets Syncthing clear that metadata when removing an otherwise empty directory. Every append-only source target has an anchored root-relative entry such as `/append-only-source`. Install the ignore file on both machines because Syncthing keeps it local. Only use `--replace-ignore` after reviewing the existing file and preserving a copy outside the music root. The setup scripts read the append-only folders from each machine's udl configuration, so a folder cannot be left out by accident. Run both scripts on both devices whenever an append-only source is added. [Ignore patterns](https://docs.syncthing.net/users/ignoring.html)

### Compare, delete and recover

- `udl library status` lists files present on only one side, size differences, case and Unicode variants, Syncthing conflict copies, recorded tracks whose file is missing, and download records that conflict. Any of these exits `5`. Lines that start with `Note:` list tracks without a download record (`no record`), archive IDs without a state row (`archive only`) and IDs that a machine has not recorded yet (`id not recorded`). Notes alone do not change the exit code.
- `udl library status --deep` also hashes every file on both machines. It finds files with the same size and different bytes, and exits `5` for notes too. It reads the whole library, so run it before activation, after reconciling and after a rollback, not on a schedule.
- `udl library delete <path>...` shows the local and peer paths and asks `[y/N]`. After you confirm, it reads the configuration and checks both machines again. It stops if the configuration or either library root changed. Then it moves each file into `.udl-quarantine/<time>/<original path>` under its own library root. A file that changed in the meantime is put back under its name, and the copy in quarantine is kept. Use the same command after a hand delete to finish the deletion, or restore the file from the remaining side if the deletion was accidental. `--no-input` declines deletion.
- A result of `unknown` means the connection failed after the request was sent. Run `udl library status` before trying again.
- A `.sync-conflict-*` file preserves one of two concurrent edits. Compare both copies and keep the desired version. Use `udl library delete` on the unwanted copy. Recover a previous remote replacement from `.stversions` using the Syncthing GUI if needed.
- `udl library append-only sync` copies missing append-only files both ways. It hashes every append-only file on both machines on each run and publishes with a no-clobber hard link. Name and content collisions leave existing files intact.

**Quarantine.** udl never empties it, so deleted tracks keep using disk space. Syncthing, Navidrome and udl ignore the folder. To recover a track, move it back to its original path. To free space, check the size on each machine and remove old entries by hand once nothing has the files open and you have a backup:

```sh
du -sh /srv/udl-mirror/library/.udl-quarantine
```

**Renames.** Renaming or moving a file on one machine creates the new name on the other and leaves the old name there, because deletions are never replicated. `udl library status` lists the old name as present only on the peer. After checking that the new name has arrived, run `udl library delete <old name>` to clear it. Append-only files must keep their names.

**Copying files into the library by hand.** Copy to a name ending in `.tmp` and rename it when the copy is complete, so Syncthing and Navidrome never see part of a file.

### Append-only recovery and downloader records

A track missing on one machine is copied back from the surviving copy at the next append-only sync. `udl library delete` refuses append-only tracks with no override. This version has no deliberate exclusions. Resolve reported collisions or renamed copies before expecting a missing path to refill.

`status`, `delete` and `append-only sync` require the peer’s configuration. For SSH, set both `library_sync.peer.udl_path` and `library_sync.peer.udl_config` to literal absolute paths on the server. Each field supplies a single path with no command arguments. With an empty `ssh_host`, the test backend loads `udl_config` as a second local config and runs the same steps in-process.

The sender looks up the exact relative path in its SoundCloud state. Only a one-to-one pairing of path and provider ID qualifies. UDL never guesses from filenames or tags.

Before a file becomes visible, the receiving machine checks its size and SHA-256, takes its own downloader source lock and reads its records again. It refuses the file, and reports `record_conflict`, if the path belongs to another ID, the ID is recorded for another path, a record is ambiguous or cannot be read, or the phone receiver has an unfinished history line. Otherwise it links the file into place without replacing anything, appends the ID with its own absolute path to its state, then appends the ID to its yt-dlp archive. It skips IDs already present in each file independently. No machine writes the other machine's records directly.

**Tracks without a record.** Older files can have no state row. UDL copies them like any other file but never invents an ID. The run that copies one exits `5` with `no id`. When both machines hold the same bytes and neither has a record, later runs list the file as `unmapped` and succeed. Keep these files and the existing history as they are. An archive ID without a state row is reported and is not copied to the other machine, so do not enable downloads for that source there: the other machine could fetch the track again under a new name.

Use `--dry-run` to preview copies and IDs without writing. Exit `5` means a collision, a renamed copy, a record conflict, a file that failed or an incomplete recording. A file that cannot be read is reported and the rest continue. A lost connection ends the run. The next run picks up what is missing, because each file is finished on its own. One run is limited to 15 minutes; use `--timeout 2h` for a large first transfer.

The hidden commands `library append-only ids`, `check-record`, `record` and `receive` and `library quarantine` are the peer's side of these operations. They read only that machine's configuration. The server needs no reverse SSH connection.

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

`udl library scan --wait-settled --if-changed` compares the name, size, modification time and inode of every visible file with the last successful scan. If nothing changed it exits at once. Otherwise it waits until the files have been unchanged for `settle_seconds`, takes the lock at `library_sync.navidrome.scan_lock`, scans, waits for Navidrome to finish and saves the result. It needs no source list.

Syncthing, downloads in progress and a sleeping Mac do not hold up a scan. Syncthing and udl make a file visible only when it is complete, and Navidrome skips dot files and dot folders. Keep Navidrome's `ND_SCANNER_IGNOREDOTFOLDERS` at its default of `true`. If Syncthing is configured, pending files or a stopped folder appear as a warning. A server `udl sync` can request a scan after publishing with `scan_after_sync: true`. [Navidrome options](https://www.navidrome.org/docs/usage/configuration/options/)

Use one lock file per Navidrome instance. Different accounts can share it only if you create it, and give its folder and the file group write access, before their first scan.

### Phone publications

A phone publication folder can be mounted over the same subpath of the mirror inside the Navidrome container. Navidrome then plays the phone worker's copy and never sees the mirror's copy at that path. Keep this arrangement during the cutover:

- The phone worker's folder is the only playback copy at that path. The worker never writes to the mirror, and nothing else writes to the worker's folder.
- The [Mac handoff](../deploy/phone-likes/MAC.md) and its records stay as they are. The Mac remains the only machine that writes to Rekordbox.
- These folders have no append-only records in the shared library. Do not attach them to an existing Likes source or add IDs for them. By default they are ordinary Syncthing files.
- An edit on the Mac reaches the mirror's hidden copy but not playback. Compare the copies to notice it.

Write down each publication path separately: the worker's folder, the path in the container and the subpath in the mirror. For every one, compare what Navidrome sees at that path with the mirror's copy. Run this in the Compose project's folder from an account that can read the mirror:

```bash
(
set -euo pipefail
played="$MAC_LIBRARY_PATH/phone-likes"          # the path inside the container
mirrored=/srv/udl-mirror/library/phone-likes    # the same path in the mirror
lists=$(mktemp -d)
trap 'rm -rf -- "$lists"' EXIT
hash_files='set -eo pipefail; cd "$1"
find . -name ".*" ! -name . -prune -o ! -type d -print0 | LC_ALL=C sort -z | xargs -0 -r sha256sum'
docker compose exec -T navidrome sh -c "$hash_files" sh "$played" >"$lists/played"
bash -c "$hash_files" bash "$mirrored" >"$lists/mirrored"
test -s "$lists/played"
diff "$lists/played" "$lists/mirrored"
echo "Both copies match"
)
```

Only the line `Both copies match` is a pass. A missing folder, an unreadable file or an empty publication folder fails.

Do not activate the sync while any pair differs. A file only in the worker's folder normally means that the Mac has not collected it yet. For different bytes, decide which copy is right before changing anything.

To protect such a folder from deletion through udl, add a separate source for it in both configurations, with its own ID, `enabled: false`, `append_only: true` and its own empty state file. Never use the state file of the handoff or of another source. Its tracks are then listed as `unmapped`.

## Cutover

Run in order. In the examples, `server` is the Linux SSH alias, `apt` is assumed for package installation on Linux, and the Syncthing service runs as the library account. Fill in the device IDs and actual state and Rekordbox directories. Stop at the first step that fails: each one is a condition for the next. The setup scripts read the append-only folders from udl's configuration. They reject symlink aliases and folders that do not exist yet, so create an empty append-only folder (`mkdir`, with the exact spelling, on both machines) before configuring Syncthing. If a source uses the entire library root, give it a dedicated subfolder before configuring Syncthing.

### 0. Save what you need to go back

1. Copy the music library, the state and archive files and the Rekordbox folder to a disk outside the shared root on each machine that has them.
2. Save the server's Compose file, the Navidrome environment, every udl configuration, the LaunchAgent plists and the old udl binaries.
3. Save a list of `sha256sum` results for both libraries. Compare it after the cutover to show that no existing file changed.
4. Check the last weekly database export (next step). Do not continue without a recent copy.

### 1. Retire the one-way writer

The old Navidrome remote build has **two** ways to push: a LaunchAgent that runs `udl navidrome push` every 15 minutes and at load, and a hook that runs after a successful `udl sync`. Both use rsync `--delete-delay` and can remove tracks that exist only on the server. Retire both before enabling Syncthing. Pause any other scheduled UDL sync jobs while reconciling and cutting over.

**Refuse the push on the server first.** Change the restricted SSH command so that it rejects the mirror push and still allows `export-db`, or remove the push key if the export uses a different one. This stops both paths even if an old binary or job survives on the Mac. Then try the old push's SSH command with a harmless argument and confirm that it is refused, and that an export still works.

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

Confirm the push job is absent and no push process remains. The old hook runs for a successful, non-dry sync when the standalone Navidrome feature config has top-level `enabled: true` and `mode: remote`. `internal/app/navidrome_postsync.go` gates the hook on sync success. `internal/navidrome/manager.go` checks `enabled` and chooses `SyncMirror` in remote mode. Put one plain top-level line `enabled: false` in every old config that a normal sync job can read. Current udl does not read these files, so this changes nothing else. A file that serves a local Navidrome can keep `enabled: true` if it also has the plain line `mode: local`. The check at the end of this step accepts no other form, and checks every file by itself. Check `--navidrome-config` and `UDL_NAVIDROME_CONFIG` first. They select an explicit file. Otherwise the old build merges `$XDG_CONFIG_HOME/udl/navidrome.yaml` (default `$HOME/.config/udl/navidrome.yaml`) with `udl.navidrome.yaml` in its working directory.

```sh
old_navidrome_config="${XDG_CONFIG_HOME:-$HOME/.config}/udl/navidrome.yaml"
# If the old job used an explicit file, set old_navidrome_config to it instead.
cp -p "$old_navidrome_config" "$retired/navidrome.yaml.before-library-sync"
"${EDITOR:-vi}" "$old_navidrome_config"
grep -E '^(enabled|mode):' "$old_navidrome_config"
```

**Keep the weekly database export running.** Retire the push job and its post-sync hook first, regardless of backup readiness. The weekly export is the off-server copy of Navidrome stars, plays and playlists, and it is a separate job from music sync. Leave its schedule in place and keep it on its current binary and config until its replacement passes. If that binary is the one you are about to replace, first copy it to a separate path and point the export job at that copy, with its own remote-mode config and its arguments limited to `navidrome export-db`. Keep that config outside the music root and away from the default locations below, because normal sync jobs read those. Check its last exit status and the age of its newest copy now: a failing export means there is no recent off-server copy, so fix that before the cutover.

Current udl includes the replacement, `udl navidrome export-db --ssh-target <alias> --out <dir>` with `udl navidrome status --out <dir>`. [Off-server Navidrome backups](navidrome-backup.md) describes setup, monitoring and recovery. Switch the weekly job to it only after all of the following, and with separate rollout approval:

1. At least one copy made by current udl is stored off the server, and `udl navidrome status` passes for it.
2. SQLite `PRAGMA integrity_check` returns `ok` on a scratch copy of it.
3. The recovery rehearsal in that guide succeeds.

Until then, skip this step and keep the old weekly export running. Switching means changing the job's `ProgramArguments` to the current udl export command, not booting out the job. Keep earlier copies separately, and do not delete the job's plist.

Replace the ordinary Mac binary and update any jobs that used a different binary path. An old copy earlier on `PATH` hides the new one, so move every old copy that `type -a udl` lists into `$retired`, except the separate copy the weekly export uses. Install the same build at `/usr/local/bin/udl` on the server for the supplied scan unit and the SSH peer commands. Build from this checkout, which has no legacy push hook. A dry run is a smoke check. The legacy build also skipped the hook during dry runs, so check the binary path and the source of the build as well.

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

Now check the result. The script only reads, and takes about half a minute because it inspects every loaded job. It fails if a push job is installed or loaded, a push is running, an old configuration could still enable the push, or a listed udl can still push. Repeat `--navidrome-config` for every file that a normal sync job names, and `--udl` for every binary that a normal job uses:

```sh
./deploy/macos/check-legacy-push.sh --udl "$(command -v udl)"
```

Do not pass the binary and configuration that you kept only for the weekly export. That binary can still push, so the check would reject it. Read the export job's arguments instead, and confirm that they run `navidrome export-db` and nothing else:

```sh
plutil -extract ProgramArguments json -o - "$HOME/Library/LaunchAgents/$export_plist"
```

It cannot see shell aliases, wrapper scripts or other accounts. The refusal on the server covers those.

### 2. Compare the seed trees

Add `library_sync` and the same append-only sources on both machines, test key-only SSH, and compare the trees before enabling Syncthing. Use the existing server mirror as a seed after both checks agree. The initial Syncthing scan hashes the whole library on each machine, so allow time and disk space for the index and retained versions.

```sh
ssh -o BatchMode=yes server 'id -un; /usr/local/bin/udl --config /srv/library/.config/udl/config.yaml library append-only ids --protected-only --expect-root /srv/udl-mirror/library --json'
udl library status --deep
udl library append-only sync --dry-run
```

The first command must print the library account and a reply that contains `"version":1`. Reconcile every difference while the old push is disabled. Copy missing append-only files with `udl library append-only sync`. Then run `status --deep` again. Continue only if one of these is true:

- It exits `0`.
- It exits `5`, and apart from the list of append-only folders it prints **only** `Note: no record` and `Note: archive only` lines that match the originals you know about. Save them. Any new line later needs an explanation.

List symlinks on both machines with `find <root> -type l`. udl and Navidrome do not treat them as tracks. Replace or move them out of the library before continuing. Compare every [phone publication](#phone-publications) as well.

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
udl_config="$HOME/.config/udl/config.yaml"
./deploy/syncthing/configure-folder.sh --root "$root" --peer-device "$peer_id" \
  --state-dir "$state_dir" --rekordbox-dir "$rekordbox_dir" --udl-config "$udl_config" &&
./deploy/syncthing/check-folder.sh --peer-device "$peer_id" --udl-config "$udl_config" &&
test "$(syncthing cli config folders udl-music paused get)" = true
```

Verify that both checks pass on **both** machines, and run `check-legacy-push.sh` once more on the Mac, before running the following on either machine. The checker verifies the only peer and the exact local ignore file against the template and the append-only folders in the configuration. For a nondefault Syncthing home, pass `--home` to both scripts and to the CLI. For an explicitly addressed GUI/API, the checker accepts `--api-key-file` and `--gui-address`.

```sh
syncthing cli config folders udl-music paused set false
syncthing cli config folders udl-music ignore-delete get
syncthing cli show connections
```

Watch both localhost GUIs until their initial scans finish and the folder reports `Up to Date`. Confirm `ignoreDelete` prints `true` on both. Run `udl library status --deep` again and compare it with the result you saved. If a fresh Syncthing installation created a default share, remove that share in settings. Keep `udl-music` as the only shared music folder.

### 4. Enable scanning and the append-only agent

Apply the Navidrome mount and scanner settings above in the server's Compose project. Keep the existing data volume, the container-side music path and every phone publication mount, and mount all of them read-only. Check the effective mounts and scanner environment, then test one guarded scan. The supplied systemd service is a user unit for the library account. It reads that account's UDL config and uses its root access. The timer checks every two minutes. Run `sudo loginctl enable-linger "$(id -un)"` as that account if its user manager must run while logged out.

```sh
docker compose up -d navidrome
docker inspect "$(docker compose ps -q navidrome)" --format '{{range .Mounts}}{{println .Source .Destination .RW}}{{end}}'
docker compose exec -T navidrome printenv ND_MUSICFOLDER ND_SCANNER_SCHEDULE ND_SCANNER_WATCHERWAIT
# As the user Navidrome runs as: every folder and file must be readable. No output is a pass.
docker compose exec -T navidrome find "$MAC_LIBRARY_PATH" -name '.*' -prune -o \( -type d ! -exec test -x {} \; -print \) -o \( -type f ! -exec test -r {} \; -print \)
/usr/local/bin/udl library scan --wait-settled --if-changed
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
remote "find '$server_root/.udl-quarantine' -name from-server.mp3" | grep -q .
rmdir "$mac_test"
remote "rmdir '$server_test'"
)
```

The hand-delete status should list `from-mac.mp3` under the peer-only files. The final status should exit `0`, and the deleted files should be in `.udl-quarantine` on both machines. Play one existing track, one new track and one phone publication in a client, and check that stars and playlists are still there. Compare the phone publications again. Check the scan timer's log after a scan cycle with `journalctl --user -u udl-library-scan.service -n 25`.

### 6. Roll back

Rolling back stops new changes from crossing between the machines. Everything already copied stays where it is, and playback continues from the server's current files.

| Part | During rollback |
| --- | --- |
| Syncthing folder | paused on both machines |
| Append-only agent on the Mac | booted out and disabled, so it stays off after a restart |
| Old push job, sync hook and server push permission | **stay retired** |
| Scan timer, Navidrome mounts and phone worker | keep running |
| Weekly database export and Mac handoff | keep running |
| Audio, `.stversions`, `.udl-quarantine`, state and archive files | kept |

```sh
# Both
syncthing cli config folders udl-music paused set true
test "$(syncthing cli config folders udl-music paused get)" = true
# Mac. Set label and plist as in step 4.
launchctl disable "gui/$(id -u)/$label"
launchctl bootout "gui/$(id -u)" "$plist"
! launchctl print "gui/$(id -u)/$label"
./deploy/macos/check-legacy-push.sh --udl "$(command -v udl)"
# Linux
systemctl --user start udl-library-scan.service
systemctl --user is-active udl-library-scan.timer
```

Then check that it worked: play an existing track and a phone publication, compare the phone publications, and compare both libraries with the checksums you saved. The timer does not need Syncthing. If the new udl itself is the problem, stop the timer with `systemctl --user disable --now udl-library-scan.timer` and restore `ND_SCANNER_SCHEDULE` and `ND_SCANNER_WATCHERWAIT` from the saved Compose file, so Navidrome scans by itself. Keep the mounts.

**Never turn the old push back on**, even with Syncthing paused or removed. The server can hold tracks the Mac does not have, and the old push would delete them.

Wait for the resume to send new music if you can. If one new folder is needed on the server earlier, copy that folder by name, as the library account:

```sh
folder=sets/new-album    # an ordinary folder, never the library root
udl library status       # append-only folders are listed on the last line
rsync -rt --omit-dir-times --ignore-existing \
  --exclude '.*' --exclude '*.part' --exclude '*.partial' --exclude '*.tmp' --exclude '*.ytdl' \
  "$HOME/Music/downloaded/$folder/" "server:/srv/udl-mirror/library/$folder/"
```

This adds missing files. It does not replace or delete files, or change the folders that are already there. Never use it for an append-only folder or a phone publication: it would skip the download records. Append-only tracks can wait, or be copied with `udl library append-only sync`, which still works while Syncthing is paused.

To resume, run the step 2 comparison and both step 3 checks again, re-enable the agent with `launchctl enable "gui/$(id -u)/$label"` followed by `launchctl bootstrap "gui/$(id -u)" "$plist"`, and unpause the folder on both machines.

## Limitations

Each machine keeps its own download state. `ignoreDelete` can leave Syncthing showing an out-of-sync state after a one-sided delete until the trees converge. A delete racing with an edit can leave a conflict copy. Case-only macOS renames can need a temporary intermediate name in the regular share. Append-only paths must retain their existing names, and retagging one of these files on one machine makes a collision that udl reports until both copies match again.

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
