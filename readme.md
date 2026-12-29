# update-downloads (`udl`)

`udl` is a TUI-first app for setting up and syncing local music folders from configured SoundCloud and Spotify sources.

It replaces hardcoded orchestration with:
- YAML config (XDG user config + optional project override)
- Guided first-run setup in `udl tui`
- Validation and doctor checks
- Deterministic sync execution
- Human output by default and structured `--json` output for automation

The legacy script remains available during migration: `bin/update-downloads`.

## Current Status

- App name: `udl`
- Primary flow: `udl tui`
- v1 public release target: macOS-first, Homebrew-first
- SoundCloud runtime contract: external `scdl` + `yt-dlp`
- Spotify remains available, but is treated as beta/advanced in the first public release

## Requirements

Runtime tools:
- SoundCloud sync requires external `scdl` + `yt-dlp`
- Spotify relies on external `deemix` plus credentials. Existing `spotdl` sources are supported but deprecated.
- Rekordbox sync uses a private Python environment managed by `udl rekordbox deps`; Homebrew supplies `python@3.12`

Dependency policy:
- Homebrew installs `udl` with `python@3.12`, `scdl`, and `yt-dlp` as formula dependencies.
- Tarball installs require `scdl` and `yt-dlp` to be installed separately.
- `udl doctor` verifies compatibility for the active external tools.
- See `docs/dependency-matrix.md` for the current matrix and `docs/release-homebrew.md` for the macOS release flow.

Environment:
- `SCDL_CLIENT_ID` remains supported as an override, but the public TUI now manages the SoundCloud client ID in macOS Keychain by default
- `UDL_DEEMIX_ARL` remains supported as an override; the public TUI manages Deezer ARL in macOS Keychain by default
- `UDL_SPOTIFY_CLIENT_ID` + `UDL_SPOTIFY_CLIENT_SECRET` remain supported as overrides for Spotify+deemix conversion (fallback: `~/.spotdl/config.json`), but the public TUI manages user-owned Spotify app credentials in macOS Keychain by default

Build tooling:
- Go 1.22+

## Install

Public macOS release:

```bash
brew tap adamhalama/udl
brew install udl
```

The Homebrew formula installs `udl` and depends on `python@3.12`, `scdl`, and `yt-dlp`. Rekordbox Python packages are installed into UDL's private environment rather than the global Homebrew Python environment.

Local development install:

```bash
make install
```

Legacy script install (optional during migration):

```bash
make legacy-install
```

## Quick Start

Start with the TUI:

```bash
udl tui
```

Recommended first run:

1. Choose `Get Started`
2. Pick your music and state folders
3. Add one source
4. Review the doctor result
5. Choose `Run Sync` and start with a dry-run

Supporting CLI flows:

```bash
udl doctor
udl sync --dry-run
udl sync
udl validate
udl playlist list
udl playlist show favorites
udl rekordbox deps status
udl rekordbox playlist-sync plan
```

## Command Surface

```text
udl [global flags] <command>

Commands:
  tui
  doctor
  sync
  audit spotify
  validate
  migrate
  init
  promote-freedl
  playlist
  rekordbox
  library
  version
  help
```

Global flags:
- `-c, --config <path>`
- `--freedl-config <path>` (SoundCloud Free DL feature config; also `UDL_FREEDL_CONFIG`)
- `--playlists-config <path>` (standalone playlist config; also `UDL_PLAYLISTS_CONFIG`)
- `--rekordbox-config <path>` (Rekordbox sync config; also `UDL_REKORDBOX_CONFIG`)
- `--json`
- `-q, --quiet`
- `-v, --verbose`
- `--no-input`
- `-n, --dry-run`
- `--version`

`library` commands:
- `udl library status [--deep]` compares the configured local and peer roots and their download records. It exits `5` when differences are present and never changes files. `--deep` also hashes every file on both machines and fails on missing records. Run it before activating the sync.
- `udl library delete <path>...` shows both absolute paths, asks once, then moves the file into `.udl-quarantine` in each library, on the peer first. It never empties that folder. `--dry-run`, `--no-input`, and `--json` never move anything.
- `udl library append-only sync [--source <id>] [--timeout <duration>] [--dry-run]` copies missing append-only files in both directions with staged, verified, no-clobber hard links. All three commands require the peer configuration and the same append-only folders on both machines. A file whose path or ID the receiver already records differently is not copied. Existing files are never replaced. A missing track refills from the other machine on the next sync. Each receiver records verified SoundCloud IDs under its own source lock. See the [peer configuration and recovery steps](docs/library-sync.md#append-only-recovery-and-downloader-records) for exit `5` and reruns.
- `udl library scan [--wait-settled] [--if-changed] [--timeout <duration>]` serializes Navidrome scans with the configured lock. An unchanged library is skipped at once. Syncthing problems are printed as warnings and do not delay a scan. The default 15-minute timeout covers the lock wait, any settle wait, and the scan. Use `library_sync.navidrome.scan_after_sync: true` to run a scan after a successful download sync.

`sync` flags:
- `--source <id>` (repeatable)
- `--timeout <duration>`
- `--ask-on-existing`
- `--scan-gaps`
- `--no-preflight`
- `--plan`
- `--plan-limit <n>` (`0` = unlimited; requires `--plan`)
- `--plan-window <first|latest>` (requires `--plan`; defaults to `latest` for Spotify+deemix and `first` otherwise)
- `--progress <auto|always|never>`
- `--preflight-summary <auto|always|never>`
- `--track-status <names|count|none>`

`tui`:
- Launch with `udl tui`
- Public home screen actions include `Run Sync`, `Playlists`, `SoundCloud Free DL`, `Rekordbox Sync`, `Get Started`, `Credentials`, `Check System`, and `Advanced Config`
- First-run startup enters `Get Started` automatically when config is missing, invalid, or has zero sources
- `SoundCloud Free DL` can create and edit its separate `freedl.yaml` feature config natively from the workflow screen
- See `docs/tui.md` for keybindings, onboarding flow, sync options, and known limitations
- Release packaging notes live in `docs/release-homebrew.md`

`playlist` commands:

- `udl playlist list`: list configured standalone playlists and cached snapshot status.
- `udl playlist show <id>`: inspect a saved snapshot without contacting Apple Music.
- `udl playlist refresh <id>`: explicitly read Apple Music and atomically replace the saved snapshot after a successful refresh.
- `udl playlist config path|show`: inspect the selected standalone playlist configuration.
- Opening the TUI playlist screen is cache-only. Failed or canceled refreshes preserve the last valid checksummed snapshot.
- Snapshot comparison counts duplicate track occurrences, so repeated playlist items are not collapsed.

`rekordbox` commands:

- `udl rekordbox config path|show`: inspect the standalone Rekordbox configuration.
- `udl rekordbox deps status|ensure|reset`: inspect, create/repair, or remove UDL's private `pyrekordbox` environment.
- `udl rekordbox playlist-sync plan [flags]`: create a checksummed, read-only mirror plan.
- `udl rekordbox playlist-sync show --plan-file <path>`: verify and display a saved plan.
- `udl rekordbox playlist-sync apply --plan-file <path> [--backup-dir <path>] [--force]`: validate the unchanged plan, recheck the database, write a full backup, and then apply.
- Planning flags include Music/Rekordbox name or ID selectors, `--mapping`, `--mode mirror`, `--out`, runtime overrides, and `--create-playlist`.
- Apply is fail-closed: missing, ambiguous, and duplicated tracks are listed with artist, title, and path, and no partial mirror is written.
- Plan SHA-256 values are integrity checks, not cryptographic signatures.
- Effective apply backup precedence is CLI `--backup-dir`, then the checksummed plan value, then standalone config/default. The default resolves from `~/Music/udl-rekordbox-backups`.
- After a verified Rekordbox write, udl keeps the five newest automatic backups in the selected backup root, ordered by the timestamp in each folder name.
- Never run apply while Rekordbox is open. Use global `--dry-run` to validate a complete plan and report the effective backup location without writing a backup or database changes.
- `udl rekordbox import-source <source-id> [--genre <name>] [--step-seconds N] [--backup-dir <path>] [--force] [--new-only[=false]]` imports downloaded files from a Spotify or SoundCloud `scdl` source into Rekordbox. Spotify uses playlist order. SoundCloud oldest first reverses likes, tracks, reposts, and other user streams that enumerate newest first, while sets and playlists keep their position order. Files come from the source state file. By default, existing rows keep their Date Added and new imports follow every existing source row and the current time. `--new-only` selects this mode for one run. `--new-only=false` allows Date Added changes to put existing and new tracks in source order. Sources with `sync.append_only: true` always use new-only mode. `--genre` replaces file tags only when given. `--dry-run` prints the mode and its reason, status counts, first/last imports, genres, and existing/local-not-remote counts. A real run needs Rekordbox and RBxport closed and writes a full backup first.
- `udl rekordbox import-likes [--approval <file>] [--skip <id> | --restore <id>] [--force]` imports approved SoundCloud Likes at Date Added values reserved for the batch; see below.
- `udl rekordbox analyse`: analyse selected collection tracks; see the analysis section below.
- `udl rekordbox snapshot` and `udl rekordbox changes` inventory the library and report which changes are visible to the local update counter.
- Rekordbox sorts Date Added by `created_at`; RBxport sorts by the day only (`StockDate`) and breaks ties by database row order, so tracks imported on the same day in another order keep that order in RBxport.

### Import approved Likes at reserved dates

`import-source` always adds new tracks after every existing one. If one Like in
a batch fails to download, it would normally end up after the Likes that
succeeded. `import-likes` reserves a Date Added for every approved Like first,
so a late track can take its place between them.

```bash
udl rekordbox import-likes --approval /private/path/<name>.approval.json --dry-run
udl rekordbox import-likes --approval /private/path/<name>.approval.json
udl rekordbox import-likes                 # retry after missing tracks arrive
udl rekordbox import-likes --skip <id>     # pause one Like, keep its date
udl rekordbox import-likes --restore <id>  # resume it at the same date
```

The [worker saves the approval](docs/library-sync.md#save-approved-likes-for-a-rekordbox-import).
The command works only for a source with the ID `soundcloud-likes`, a SoundCloud
Likes URL and `adapter.kind: scdl`. It takes the music folder and Rekordbox
library from the configuration and has no option for a date, a file or another
library. Append-only sources, and folders shared with one, are refused. So is a
state file inside the music folder or an append-only folder. The `target_dir` of
this source and of every append-only source must be absolute, as must the state
file path. A library whose `master.db` or `share` is a symlink can be previewed
but not written.

- The first run saves all dates, one second apart, before importing anything.
  They follow the current time, every existing source track and every earlier
  reservation.
- Each file must match the worker's verified path, size and SHA-256. A Like
  without a verified file stays `waiting`. Files found on disk never add
  themselves to a batch.
- Existing rows are never updated. Before writing, and again before committing,
  the import checks the Rekordbox library ID, the track before the batch, its
  imported siblings, its date range and every file. If one of these rows changed,
  the pending tracks of that batch are `refused`; other batches continue.
- A Like older than one that already has a Date Added gets no reserved date, even
  if there is unused time between two rows. It is `not reserved`, and
  `import-source` can still add it as the newest track.
- `import-source soundcloud-likes` leaves reserved Likes alone, adds newer tracks
  after the reserved dates, and refuses `--new-only=false` while a date is
  pending. Skipped Likes also keep their dates. Other sources are unaffected.
  This holds whichever relative path, symlink or letter case names the library.
- Only one Likes import runs at a time. If `udl` is killed during a write, the
  next import is refused until the process writing to Rekordbox has exited.
- A run interrupted after Rekordbox committed is recognised and finished by the
  next run. Each reservation saves the file it will use and a random Rekordbox
  row UUID before the first write. Only a row with that UUID, the reserved path
  and date, and a file that still matches the worker's record is accepted. A
  foreign row, changed bytes, or a second row with the same name (ignoring case)
  or date is `refused`.
- Once an import has been tried, its Like keeps that exact file. If the worker
  later records different bytes or another path, the Like is `refused`.
- Planning reads a temporary copy of `master.db` and its WAL. If Rekordbox keeps
  writing while the copy is made, run the command again.
- The command exits with the partial-success code if a Like was refused
  or not reserved.

Reservations are kept in a private `<state-file>.slots-<id>.json` file, tied to
this source, music folder and Rekordbox library. Do not edit or delete it. If it
is lost, pending dates cannot be recovered. If you restore a Rekordbox backup
taken before an import, pending Likes in the affected batches are refused.

The checks detect damaged or mismatched data. They cannot detect a deliberate
forgery by someone who can write to your private state folder. Unliking or
liking a track again can change the worker's order; a pending Like whose order
relative to its batch changed is refused. A refused Like keeps its reservation,
so `import-source` will not add it either.

Rekordbox sorts by the full timestamp. RBxport sorts by day and then by database
row order, so a late track can appear out of order there.

### Audit Spotify downloads

```bash
udl audit spotify
udl audit spotify --source favorites --json --verbose
```

This offline check reads saved Spotify IDs and local files for configured Spotify
sources, including disabled ones and legacy spotDL records. It never runs a
downloader, changes state, or checks current playlist membership or availability.
The report includes track names and IDs. Keep it private.

Each source gets a summary. By default the command lists discrepancies with their
reasons. Use `--verbose` for every record, `--quiet` for totals, or `--json` for one
JSON object per line. A failed read or invalid record returns a nonzero exit code.
A completed scan with discrepancies exits successfully.

- **present** means a nonempty file at the saved path, a matching Spotify ID in
  an MP3 tag, or a unique normalized filename match. The reason identifies which.
- **moved** means a candidate exists elsewhere in the source folder.
- **ambiguous** means files or records compete, or the embedded ID conflicts.
- **missing** means no matching file was found. A renamed, untagged file may
  still exist. **unknown** means the record lacks reliable evidence or has an unsafe path.

A filename alone cannot confirm a recording. Review candidates before any retry.
A failed deemix track with no published audio stays eligible for the next sync
that selects it. A full `--scan-gaps` plan includes older missing tracks that
break-on-existing can skip. Country restrictions appear as `country-restricted`
when deemix reports one and the attempt fails. Catalog misses remain skips.

### Rekordbox analysis

Build the separate `udl-rbl-analyse` helper with `make analyser`, then pass `--analyser tools/rbl-analyse/target/release/udl-rbl-analyse` (or put it on `PATH`). Select tracks with repeatable `--content-id <id>` or `--path-prefix <dir>`, `--playlist <name-or-id>`, or `--all`. The default `--mode rbxport` follows tempo changes; `--mode rekordbox` uses one constant tempo. Both use RBxport's analyser. `import-source --analyse [--analysis-mode rbxport|rekordbox]` also analyses newly imported tracks.

The BPM range comes from the config, default 108–215 BPM (Rekordbox's own setting; RBxport defaults to 70–180, which halves fast tracks):

```yaml
rekordbox:
  analysis:
    bpm_min: 108
    bpm_max: 215
```

Both values must lie in 40–300 and `bpm_min` must be below `bpm_max`; `udl validate` and the analysis commands reject anything else. udl passes the range as `--bpm-min`/`--bpm-max`, so rebuild the helper (`make analyser`) after updating udl; an older helper rejects those flags.

Existing valid analysis is skipped unless `--reanalyse` is supplied. `--dry-run` plans without writing; `--force` skips interactive confirmation. Key notation is detected from `djmdKey.ScaleName`; override it with `--key-notation classic|alphanumeric`. A real run refuses active Rekordbox/RBxport processes, writes a full backup first, then publishes `ANLZ0000.DAT/.EXT/.2EX` and updates metadata. `--allow-running-on-copy` bypasses the process check only for an independent copy outside both the default and configured live libraries; shared database files, analysis folders, and WAL/SHM sidecars are refused.

### Rekordbox change reports

```bash
udl rekordbox snapshot --out before.json
udl rekordbox snapshot --out after.json
udl rekordbox changes --since before.json --to after.json
udl rekordbox changes --since before.json --rekordbox-db-dir /path/to/library --json
```

With no `--out`, snapshots get a UTC timestamped filename under `defaults.state_dir/rekordbox/snapshots/`. Output paths must be outside the library and must be new files. Without `--to`, `changes` captures the current library in memory. Both capture commands accept `--rekordbox-db-dir` and use the existing Rekordbox Python runtime. Run `udl rekordbox deps ensure` to prepare it.

Close Rekordbox and RBxport before capturing. To capture an independent copy while either is running, use `--allow-running-on-copy`. The copy must be outside the known live libraries, have its own database and analysis files, and have no WAL or SHM sidecars. Capture opens a private copy of `master.db` and any WAL in read-only mode. Comparing two saved snapshots requires neither Python nor access to the library.

Snapshots include the registry's local update count, each table's maximum row counter, and each row's UUID, tombstone state, counter, and SHA-256 hash for tracks, playlists, playlist entries, genres, cues, cue aggregates, My Tags, and their memberships. Row hashes include stored IDs and tombstone state. They exclude `rb_local_usn`, `usn`, `rb_local_synced`, `rb_data_status`, `rb_local_data_status`, `updated_at`, `CueUpdated`, `AnalysisUpdated`, `TrackInfoUpdated`, and `created_at` outside the track table. Track `created_at` contributes to Date Added. Cue aggregate JSON is hashed by value with array order preserved.

Compare snapshots from the same library lineage in time order. A changed row is marked as caught when its counter advanced, is above the earlier snapshot's registry count, and is at most the later snapshot's count. Missing rows and newly tombstoned rows are reported as deletions. A physical deletion or a NULL row counter cannot be caught. A row stamp can establish visibility to a counter scan between the two captures. Multiple edits to a row between captures can share the same report entry.

All regular, non-symlink files named `ANLZ*` under `share/PIONEER/USBANLZ` and `masterPlaylists6.xml` are hashed separately. Their changes have no row counter. A different SQLite schema fingerprint stops the comparison.

### Free download promotion

`promote-freedl` flags:
- `--free-dl-dir <path>` (required)
- `--library-dir <path>` (required)
- `--write-dir <path>` (optional sandbox output root; keeps `--library-dir` untouched)
- `--target-format <auto|wav|mp3-320|aac-256>` (default `auto`)
- `--apply` (default is preview-only)
- `--overwrite` (allow overwriting existing outputs in `--write-dir`)
- `--probe-timeout <duration>` (default `2s`, used for per-file `ffprobe` title/audio probes)
- `--min-match-score <0-100>` (default `72`)
- `--ambiguity-gap <n>` (default `8`; if top-vs-second match score gap is smaller, skip as ambiguous)
- `--aac-bitrate <value>` (default `256k`)
- `--mp3-bitrate <value>` (default `320k`)
- `--min-aac-kbps <n>` (default `256`)
- `--min-mp3-kbps <n>` (default `320`)
- `--min-opus-kbps <n>` (default `192`)
- `--replace-limit <n>` (default `0`, unlimited)
- Matching prefers embedded metadata (`Title`, `Artist`, and source URL/comment when present); filename stem is used only as fallback.
- In-place replacement is done when `--write-dir` is omitted; this preserves existing library file paths.
- For mixed-extension libraries, `--target-format auto` is recommended for in-place replacement (`.mp3` -> MP3, `.m4a/.aac/.mp4` -> AAC). Incompatible target-format/file-extension pairs are skipped.
- AAC files can still appear as `VBR` in some DJ/file managers even when encoded with `-b:a 256k`; `promote-freedl` quality checks use effective bitrate from `ffprobe` stream/format/size+duration data.

## Config

Choose one download config with `--config` (`-c`) or `UDL_CONFIG`. Without
either, udl looks for `./udl.yaml` and the user file
(`$XDG_CONFIG_HOME/udl/config.yaml` or `~/.config/udl/config.yaml`). If both
exist, udl stops and asks you to select one. Pin an absolute path for services,
for example `udl -c /etc/udl/config.yaml sync --no-input`. Flags take precedence
over environment overrides, then the selected file and built-in defaults.

Version 1 remains readable. Both versions reject unknown keys, duplicate keys
and extra YAML documents. Older version-1 validators reject version 2.
See [config migration](#move-the-download-config-to-version-2) before upgrading.

Supported config env overrides:
- `UDL_CONFIG`
- `UDL_FREEDL_CONFIG`
- `UDL_PLAYLISTS_CONFIG`
- `UDL_REKORDBOX_CONFIG`
- `UDL_STATE_DIR`
- `UDL_ARCHIVE_FILE`
- `UDL_THREADS`
- `UDL_CONTINUE_ON_ERROR`
- `UDL_COMMAND_TIMEOUT_SECONDS`
- `UDL_SPOTDL_BIN`
- `UDL_SCDL_BIN`
- `UDL_DEEMIX_BIN`
- `UDL_DEEMIX_ARL`
- `UDL_SPOTIFY_CLIENT_ID`
- `UDL_SPOTIFY_CLIENT_SECRET`

`udl` also loads `.env` and `.env.local` from the current working directory at startup.
- `.env.local` is intended for developer-machine overrides (for example `UDL_DEEMIX_BIN=/Users/you/.local/bin/deemix-bambanah`).
- Existing process env vars still win (dotenv files do not override already-set variables).
- Keep secrets out of committed files; `.env.local` is gitignored in this repo.

Standalone playlist definitions live in `playlists.yaml` (user), `./udl.playlists.yaml` (project), or the explicit `--playlists-config` path. They map a stable UDL playlist ID to an Apple Music playlist name or persistent ID and may define default FreeDL and Rekordbox destinations.

Rekordbox mappings live in `rekordbox.yaml` (user), `./udl.rekordbox.yaml` (project), or the explicit `--rekordbox-config` path. New configurations default to `~/Library/Pioneer/rekordbox` and `~/Music/udl-rekordbox-backups`; `~` is resolved for the current user at runtime. Existing files and explicit paths are preserved.

Example:

```yaml
version: 2
defaults:
  deemix:
    bitrate_kbps: 320
  scdl:
    name_format: "{title} [{id}]"
    playlist_name_format: "{playlist[title]}_{title} [{id}]"
  state_dir: "~/.local/state/udl"
  archive_file: "archive.txt"
  threads: 1
  continue_on_error: true
  command_timeout_seconds: 900
sources:
  - id: "soundcloud-likes"
    type: "soundcloud"
    enabled: true
    target_dir: "~/Music/downloaded/sc-likes"
    url: "https://soundcloud.com/your-user"
    state_file: "soundcloud-likes.sync.scdl"
    sync:
      break_on_existing: true
      ask_on_existing: false
      local_index_cache: false
      # SoundCloud scdl only: preserve every existing file/state/archive entry.
      append_only: false
      # SoundCloud: newest_first (default) or oldest_first.
      download_order: newest_first
    adapter:
      kind: "scdl"
      extra_args: ["-f"]

  # Optional separate SoundCloud free-download flow:
  # - id: "soundcloud-likes-free"
  #   type: "soundcloud"
  #   enabled: false
  #   target_dir: "~/Music/downloaded/sc-likes-free"
  #   url: "https://soundcloud.com/your-user"
  #   state_file: "soundcloud-likes-free.sync.scdl"
  #   sync:
  #     break_on_existing: true
  #     ask_on_existing: false
  #     local_index_cache: false
  #   adapter:
  #     kind: "scdl-freedl"

  - id: "spotify-groove"
    type: "spotify"
    enabled: true
    target_dir: "~/Music/downloaded/spotify-groove"
    url: "https://open.spotify.com/playlist/replace-me"
    state_file: "spotify-groove.sync.spotify"
    # Optional. Allow imports to reorder Date Added for this source.
    # rekordbox_import:
    #   new_only: false
    sync:
      break_on_existing: true
      ask_on_existing: false
    adapter:
      kind: "deemix"
      extra_args: []

  # Deprecated Spotify source using spotdl:
  # - id: "spotify-groove-legacy"
  #   type: "spotify"
  #   enabled: false
  #   target_dir: "~/Music/downloaded/spotify-groove"
  #   url: "https://open.spotify.com/playlist/replace-me"
  #   state_file: "spotify-groove-legacy.sync.spotify"
  #   adapter:
  #     kind: "spotdl"
  #     extra_args: ["--headless", "--print-errors"]
```

### Download settings in version 2

- Deemix requests 320 kbps by default. Set `defaults.deemix.bitrate_kbps` or a single source's `adapter.bitrate_kbps` to `128` or `320`. Remove bitrate flags from `extra_args`.
- For ordinary scdl downloads, each of `adapter.name_format` and `adapter.playlist_name_format` overrides its matching `defaults.scdl` key. Omit a key at both levels to inherit the current scdl setting. Append-only sources always use their own fixed title and ID. They reject source naming overrides.
- Quote scdl patterns. Include `{title}` or `{id}`. Other supported fields are `{user[username]}`, `{playlist[title]}`, `{playlist[id]}` and `{playlist[tracknumber]}`. For example, `"{playlist[title]}_{title}"` prefixes a title with the playlist name. Use letters, digits, spaces, dots, underscores, parentheses, brackets and hyphens as separators. Paths, raw yt-dlp substitutions and competing scdl naming flags are rejected.

Notes:
- Spotify sources must explicitly set `adapter.kind` (`deemix` or `spotdl`); there is no silent default for Spotify.
- SoundCloud sources support `adapter.kind: scdl` (default stream-rip flow) and `adapter.kind: scdl-freedl` (separate free-download-link flow).
- `rekordbox_import.new_only` defaults to `true` for Spotify and SoundCloud `scdl` sources. To allow full reordering, set `new_only: false` under `rekordbox_import` on the source. `udl validate` rejects this value when the source has `sync.append_only: true`.
- Use `adapter.kind: deemix` for Spotify. The deprecated `spotdl` adapter remains available for existing configurations.
- Spotify+`deemix` supports the same preflight planning controls as SoundCloud (`break_on_existing`, `ask_on_existing`, `--scan-gaps`, `--no-preflight`) and tracks known Spotify IDs in the source state file.
- Interactive `--plan` supports SoundCloud+`scdl` and Spotify+`deemix`. Spotify plans default to the latest remote window; use `--plan-window first` to inspect playlist order from the beginning.
- Spotify's `latest` plan window sorts by Spotify `added_at` before applying `--plan-limit`. When no added times are available, it uses the playlist tail in reverse order as the deterministic fallback.
- Spotify `break_on_existing` walks the playlist from the newest track (latest `added_at`, else the playlist tail, since Spotify appends new tracks) back to the first track already on disk, so newly added tracks are found without `--scan-gaps`.
- Without Web API access, Spotify playlists are read through the public embed page, which names the first 100 tracks; its anonymous session reads the full track list and added times. If the full list cannot be read and the embed page shows 100 tracks, the source fails instead of syncing a cut-off list.
- Spotify+`deemix` preflight now treats known tracks missing from `target_dir` as `known_gaps` (SCDL-style), so deleted local files are re-planned automatically.
- In default compact mode, Spotify+`deemix` progress is rendered as live per-track/global bars with persistent `[done]/[skip]/[fail]` lines. Raw deemix stack/progress chatter is suppressed; use `--verbose` for raw subprocess output.
- Compact mode now preserves source preflight summary lines by default. Use `--preflight-summary never` to hide them.
- Use `--progress` to control bar rendering (`auto` by TTY, `always`, `never`).
- Use `--track-status` to control persistent per-track lines (`names`, `count`, `none`).
- For Spotify playlists with `--no-preflight`, `udl` still enumerates public playlist tracks and executes deemix per track so metadata cache priming remains active.
- `deemix` binary resolution prefers `UDL_DEEMIX_BIN`, then `deemix` from `PATH`.
- SoundCloud client ID resolution order is `SCDL_CLIENT_ID`, then macOS Keychain (`service=udl.soundcloud account=client_id`).
- Deezer ARL resolution order is `UDL_DEEMIX_ARL`, then macOS Keychain (`service=udl.deemix account=default`). Interactive flows can save ARL in Keychain.
- Spotify app credential resolution order for deemix conversion is `UDL_SPOTIFY_CLIENT_ID`/`UDL_SPOTIFY_CLIENT_SECRET`, then macOS Keychain (`service=udl.spotify` accounts `client_id` and `client_secret`), then `~/.spotdl/config.json` (`client_id`/`client_secret`).
- For Spotify+`deemix`, `udl` primes deemix's Spotify cache per track (title/artist/album) before each run to avoid known upstream Spotify plugin crash paths.
- For Spotify+`deemix`, `udl` now treats `GWAPIError: Track unavailable on Deezer` as a per-track skip (keeps source running, does not append skipped IDs to state).
- Spotify state entries now persist optional metadata (`title`, `path`) for stronger local-existence detection when Spotify API metadata is unavailable.
- If Spotify Web API playlist preflight is blocked (for example `403`), `udl` falls back to parsing public playlist HTML to enumerate track IDs and keep deterministic planning.
- Upstream `deemix`/`deezer-sdk` transport behavior is security-sensitive (historically includes insecure request paths). Treat Deezer ARL and Spotify app credentials as secrets and run only on trusted networks.
- `udl tui` now includes a `Credentials` screen for saving, updating, and clearing managed Keychain entries.
- Legacy Spotify path uses `spotdl` and prefers a managed binary at `~/.venvs/udl-spotdl/bin/spotdl` when present (or `UDL_SPOTDL_BIN` when set), falling back to `spotdl` from `PATH`.
- For Spotify+`spotdl`, shared/default Spotify app credentials can be globally throttled (for example `Retry after: 86400`); prefer user-owned Spotify app credentials in `~/.spotdl/config.json` or env/keychain.
- As of February 2026, upstream `spotdl 4.4.3` has known failures for some playlist metadata paths (`/playlists/{id}/tracks` 403) and missing artist fields (for example `genres`). Use a patched build or prefer `adapter.kind: deemix` where possible.
- If `spotdl` reports `Valid user authentication required` and prompts are allowed (TTY, no `--no-input`), `udl` retries once with `--user-auth`.
- If Spotify retry runs with `--headless`, OAuth remains manual copy/paste; for interactive runs, remove `--headless` so browser-led auth can complete normally.
- `udl` creates a temporary deemix runtime directory per source run (`config/.arl`, `config/spotify/config.json`) and removes it after completion.
- `udl` treats deemix Spotify-plugin stack traces as failures even when upstream exits `0`, to avoid false-positive success/state writes.
- For SoundCloud sources, `udl` injects `--yt-dlp-args "--embed-thumbnail --embed-metadata"` automatically when `--yt-dlp-args` is not explicitly provided.
- `udl` also injects a per-source SoundCloud download archive file under `defaults.state_dir` (for example `soundcloud-clean-test.archive.txt`) unless `--download-archive` is explicitly set in custom `--yt-dlp-args`.
- SoundCloud sync uses a state file (`scdl --sync`) and preflight diff by default to estimate remote-vs-local changes before execution.
- SoundCloud sources support two separate adapter flows:
  - `adapter.kind: scdl` (current/default stream-rip flow)
  - `adapter.kind: scdl-freedl` (new free-download-link flow using each track's SoundCloud `FREE DL`/purchase URL)
- The TUI `SoundCloud Free DL` workflow uses a separate feature config at `$XDG_CONFIG_HOME/udl/freedl.yaml`, `~/.config/udl/freedl.yaml`, `./udl.freedl.yaml`, or `--freedl-config`. Native edits save to `--freedl-config` when set, otherwise to the user `freedl.yaml`; a project `udl.freedl.yaml` is still loaded as an override and shown as a warning in the editor.
- If no enabled Free DL jobs exist, the TUI opens setup automatically. Existing jobs can be managed from the Free DL job list with `e`, and new jobs can be added with `a`.
- A Free DL TUI run chooses a plan limit first, streams the plan table as SoundCloud rows, local quality, and Free DL availability arrive, captures selected downloads into a configured buffer directory, builds a promotion plan from successful downloads, then confirms selected replacements. Originals are copied into the configured backup directory before any library file is replaced.
- `scdl-freedl` keeps deterministic preflight/state/archive behavior but skips tracks that do not expose a free-download link.
- `scdl-freedl` currently downloads only HypeEdit free-DL links (browser handoff opens the gate URL and waits for a completed file in `~/Downloads`). Non-HypeEdit free-DL hosts are skipped.
- `scdl-freedl` tags downloaded files with track metadata and attempts to embed SoundCloud artwork thumbnails into the resulting media file.
- Override watched browser download directory with `UDL_FREEDL_BROWSER_DOWNLOAD_DIR`.
- On macOS, HypeEdit handoff opens Helium by default. Set `UDL_FREEDL_BROWSER_APP` to force another browser app.
- HypeEdit browser handoff now uses idle-timeout behavior: default idle wait is 1 minute (even if source command timeout is higher), and active partial download activity (`.crdownload`, `.download`, `.part`, etc.) keeps the wait alive up to the source max timeout.
- Override idle timeout with `UDL_FREEDL_BROWSER_IDLE_TIMEOUT` (Go duration format, for example `45s` or `90s`).
- Browser launch/wait/post-processing failures are persisted for manual follow-up in `defaults.state_dir/<source-id>.freedl-stuck.jsonl`.
- Preflight known/gap counts are computed from both sync-state entries and SoundCloud download-archive IDs, which keeps counts accurate across interrupted runs where `scdl --sync` may not flush state.
- SoundCloud preflight is split into explicit stages (`enumerate`, `load-state`, `load-archive`, `local-index`, `plan`) and skips local media scans when there are no archive-only known entries for a source.
- `sync.local_index_cache` enables a persisted local index cache (per source under `defaults.state_dir`) to avoid repeated full target-dir rescans; cache rebuilds on miss, schema mismatch, hash mismatch, or target signature change.
- `sync.append_only: true` is supported only for SoundCloud `scdl`. It downloads resolved new track URLs into a private staging directory, atomically adds files without overwriting, and appends state/archive entries while preserving existing bytes. It rejects `--no-preflight`, Free DL, overwrite/path/template options, and unsafe adapter arguments.
- Append-only scans all enumerated entries for unknown IDs, including entries after an existing track; it ignores `break_on_existing`/`ask_on_existing` and never repairs known missing files. New files use `title [id].ext` in the target root. Existing files and Rekordbox rows are never renamed or updated. A filename collision, unexpected download ID/path, or unsupported filesystem hard link fails the source safely. A forced termination can leave a `<state_file>.append.lock`; remove it only after checking no append-only run is active.
- `sync.download_order` is a per-SoundCloud-source `newest_first` or `oldest_first` setting and requires preflight. `oldest_first` means oldest-added first according to each URL kind: yt-dlp user streams (likes, tracks, reposts, and similar feeds) enumerate newest first and are reversed; sets and playlists enumerate earliest-added position first and keep their order. It does not infer upload dates. With no saved setting, non-interactive sync keeps `newest_first` and the interactive selector keeps `oldest_first`.
- yt-dlp enumerates SoundCloud likes newest liked first and sets in their stored playlist position order. Flat-playlist output does not include dates. The underlying API can contain upload `created_at` and, for likes, event `created_at`, but yt-dlp's flat extractor drops them. Sets therefore retain their position order when `oldest_first` is selected; the setting orders enumeration and does not infer upload dates.
- Default SoundCloud behavior breaks at first existing track; use `--scan-gaps` to scan full remote list and repair gaps. `--ask-on-existing` prompts once per source (TTY only, unless `--no-input`).
- When preflight in break mode finds `planned=0`, `udl` marks the source up-to-date and skips launching `scdl`.
- If a sync is interrupted or a source command fails, `udl` automatically cleans newly created partial artifacts (`*.part`, `*.ytdl`, and `*.scdl.lock` for `scdl`).
- Compact mode progress now derives planned/global totals from structured engine events rather than parsing human log text.

## Exit Codes

- `0` success
- `1` runtime failure
- `2` invalid usage
- `3` invalid config
- `4` missing dependency/auth prerequisite
- `5` partial success (at least one source failed)
- `130` interrupted

## Testing

Run all tests:

```bash
make test
```

Run core UDL smoke suite (init/validate/doctor/sync with normal `adapter.kind: scdl`, isolated sandbox under `~/Music/downloaded`):

Required auth for real SoundCloud smoke:
- `SCDL_CLIENT_ID` must be set or saved in macOS Keychain
- network access must be available

```bash
make smoke-main SMOKE_MAIN_ARGS="--scdl-url https://soundcloud.com/<user>/<track>"
```

Optional examples:

```bash
# allow likes/profile/playlist-like URL (slower)
make smoke-main SMOKE_MAIN_ARGS="--scdl-url https://soundcloud.com/<user>/likes --allow-large-source"

# skip go test bootstrap step
make smoke-main SMOKE_MAIN_ARGS="--scdl-url https://soundcloud.com/<user>/<track> --skip-go-test"
```

Run full freedl/promotion smoke suite (isolated sandbox under `~/Music/downloaded`):

```bash
make smoke-freedl
```

Optional example (skip networked `scdl-freedl` sync smoke):

```bash
make smoke-freedl SMOKE_ARGS="--skip-sync-smoke"
```

Run both smoke suites:

```bash
make smoke-all SMOKE_MAIN_ARGS="--scdl-url https://soundcloud.com/<user>/<track>"
```

## Distribution

- CI test workflow: `.github/workflows/ci.yml`
- Tagged release build workflow: `.github/workflows/release.yml`
- Homebrew formula template: `packaging/homebrew/udl.rb`

## Migration Notes

### Move the download config to version 2

Preview a copy first. Use `--title-id` to set ordinary SoundCloud names to
`{title} [{id}]` and playlist names to `{playlist[title]}_{title} [{id}]` for
future downloads. Omit it to keep inheriting scdl names. Supported
`--name-format` and `--playlist-name-format` flags become
source overrides and take precedence over the new defaults. Existing music files keep their names.

```shell
udl -c /path/to/copy.yaml config migrate --title-id
udl -c /path/to/copy.yaml config migrate --title-id --apply
udl -c /path/to/copy.yaml validate
```

The preview lists each source and runs no downloaders. It moves repeated
320 kbps flags into one default, keeps 128 kbps overrides and leaves spotDL
sources on spotDL. A deemix source without a bitrate now requests 320.
Nested yt-dlp options such as `--no-overwrites` stay in place.

After checking the copy, repeat with the selected config. `--apply` shows
the preview again and asks before writing. It creates a private
`<config>.v1.bak-*` backup beside the file and atomically replaces only the
YAML. Restore that backup to roll back. Always use a build that enforces
`sync.append_only` with protected sources.

### Move Spotify sources from spotDL to deemix

Install `ffprobe` (included with FFmpeg) and specify the config file that owns
the source. Without `--config`, the same single-file selection rules apply. Repeat
`--source` to migrate several Spotify playlists in one operation.

```shell
udl --config ~/.config/udl/config.yaml migrate spotdl-to-deemix --source spotify-legacy
udl --config ~/.config/udl/config.yaml migrate spotdl-to-deemix --source spotify-legacy --apply
```

The first command reads the complete playlist, the spotDL state, and audio
tags. Review the counts and the new and unmatched lists before applying.
Matching prefers Spotify IDs, then ISRCs, then normalized artist and title
with durations within three seconds. The command reports duplicate local
copies linked to a matched recording and leaves all audio files in place.

Apply makes timestamped backups of the config and existing legacy state files.
It seeds a new deemix state with paths to the matched local files, switches
the selected sources to deemix, and removes `--headless` and `--print-errors`
from their adapter arguments. It then prints the deemix gap-scan plan using
the saved state. The migration itself runs no downloads.
Converted sources inherit the version 2 deemix bitrate. In version 1 the
migration supplies `--bitrate 320` if no bitrate was specified.
A migrated source is ineligible for a second migration.

### Move from the legacy script

Dual-run transition is supported:
1. Keep using `bin/update-downloads` while configuring `udl`.
2. Validate parity with `udl sync --dry-run` and then `udl sync`.
3. Switch to `udl` as the default command.
4. Remove legacy script after stable releases.

## License

The repository is MIT (see `LICENCE`) except `tools/rbl-analyse/`, which is a separate program licensed GPL-2.0-or-later (see its own `LICENSE`). It is built from RBxport's crates, run by `udl` only as a separate process, and is not included in the `udl` release archive.
