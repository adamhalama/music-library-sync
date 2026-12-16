# UDL TUI Guide

`udl tui` launches an interactive Bubble Tea interface for the main workflows:
- `Run Sync`
- `Playlists`
- `SoundCloud Free DL`
- `Rekordbox Sync`
- `Get Started`
- `Credentials`
- `Check System`
- `Advanced Config`

The current TUI uses a shared shell:
- home screen with outcome-focused navigation
- shared titlebar, badges, command summary, shortcuts, body panel, and footer
- inline plan-selection screen for interactive sync
- in-app modal prompts for confirmations/input
- compact shell fallback when terminal width is below `110` columns

## Launch

```bash
udl tui
```

Optional debug mode:

```bash
udl tui --debug-messages
```

## Navigation

- Home screen: `j/k` or up/down to move, `enter` to open workflow
- Global: `esc` returns to the landing screen when the active workflow allows back navigation and no in-workflow prompt is open
- Home screen only: `q` or `ctrl+c` quits
- Shell layout:
  - width `>= 110`: left sidebar + main panel shell
  - width `< 110`: compact top navigation strip + main panel shell

Inside active workflows, the sidebar/top navigation is informational in this stage. Workflow switching still happens by returning to the landing screen with `esc`.

## Get Started Workflow

`Get Started` is the first-run path.

- If the config is missing, `udl tui` opens this workflow automatically. For an existing file, Get Started opens Advanced Config to preserve all sources. Invalid files open there automatically.
- The workflow asks for:
  - music folder root
  - state folder
  - one starter source
- If the source needs auth, the wizard can save SoundCloud, Deezer, and Spotify credentials into macOS Keychain before the first sync.
- SoundCloud is the default and recommended path for v1.
- SoundCloud uses external `scdl` and `yt-dlp`; Homebrew manages them as formula dependencies, while tarball installs must provide them separately.
- Spotify is available but shown as beta/advanced and does not store secrets in YAML.
- Saving the starter config immediately runs `doctor` and shows one clear next step.

## Credentials Workflow

- `Credentials` is the persistent auth/status board.
- It shows SoundCloud client ID, Deezer ARL, and Spotify app credentials with:
  - health state (`missing`, `available`, `external override`, `needs refresh`)
  - storage source
  - affected workflows
  - one obvious action (`save`, `update`, `refresh`, or `clear`)
- Managed values are stored in macOS Keychain, not in `udl.yaml`.
- Environment variables and `~/.spotdl/config.json` still work as compatibility sources, but they are treated as external.

## Run Sync Workflow

`Run Sync` opens the interactive sync path.

### Source selection

- sources render in the shell sidebar once the workflow is opened
- `j/k` or up/down: move between configured enabled sources
- `space`: toggle source enabled for this run

### Interactive sync option panel

- `[` / `]`: decrement/increment plan limit
- `l`: type plan limit directly (`0` = unlimited)
- `u`: toggle unlimited plan limit
- `d`: toggle dry-run
- `t`: type timeout override (Go duration, for example `10m`, `90s`, `1h`)
- `w`: switch the plan window between `latest` and `first` for Spotify+deemix
- `p`: collapse/expand the activity panel
- `enter`: start run

`interactive sync` always runs the existing `udl sync --plan` path. Standard sync-only flags such as `ask_on_existing`, `scan_gaps`, and `no_preflight` are intentionally hidden here.

### Interactive track selector (`--plan`)

For supported sources (SoundCloud+`scdl` and Spotify+`deemix`), interactive sync enters an interactive selector before download:

- `j/k` or up/down: move
- `space`: toggle current row
- `w`: rebuild Spotify+deemix rows using the `latest` or `first` plan window
- `a`: select all toggleable rows
- `n`: clear all toggleable rows
- `enter`: confirm selection and continue run
- `q`/`esc`: cancel selection and interrupt run

Selector header includes source config context:
- source id/type/adapter
- target directory
- state file
- source URL
- current plan limit and run mode
- current plan window for Spotify+deemix (`latest` by default)

For SoundCloud sources, the download-order selector starts at `sync.download_order` from that source (`newest_first` or `oldest_first`). If it is omitted, the selector starts at `oldest_first`, matching the existing interactive default. `oldest_first` reverses newest-first user streams such as likes, tracks, and reposts; SoundCloud sets and playlists already enumerate earliest-added position first, so their order is kept.

The window control is intentionally hidden for SoundCloud because its `scdl` plan provider does not implement first/latest window switching. Spotify `latest` uses playlist `added_at` timestamps when available; public-page fallback uses the playlist tail in reverse order.

The selector is rendered inline in the main content area instead of opening a separate overlay.

Interactive sync now keeps the shell shortcuts/footer active during selection:
- the track table stays inline in the main body
- the footer shows selected, pending, skipped, and progress stub counts before the run
- the activity panel is expanded by default on wide layouts and collapsed by default on compact layouts

### Runtime prompts (sync interaction parity)

The TUI now handles sync prompts via in-app dialogs:
- confirm prompts (yes/no, default on enter)
- input prompts (including masked input for sensitive prompts such as Deezer ARL)

These prompts render as shell modals rather than full-screen prompt pages.

### Runtime output

During active sync runs, the TUI renders:
- a shell-native `Run` section with the current source headline, current track progress, and overall run progress
- per-source summary rows with lifecycle, planned count, done/skipped/failed totals, and latest track/outcome on wide layouts
- a shell-native `Activity` section with recent outcomes (`[done]`, `[skip]`, `[fail]`) plus source/sync summaries and pinned failure diagnostics

The activity panel is expanded by default on wide layouts and collapsed by default on compact layouts.

### Cancellation

During an active sync run:
- `x` or `ctrl+c`: request cancellation

Cancellation also works while waiting in plan selection or prompt dialogs.

## Check System Workflow

### Doctor

- `Check System` runs `doctor` automatically when opened
- the shell renders:
  - `Summary` with total checks and error/warn/info counts
  - `Checks` with severity-ordered checklist rows
  - `Next Step` guidance when warnings or errors are present
- missing `scdl` / `yt-dlp` checks now point users toward external tool installation or repair instead of bundled tool recovery
- when auth is missing or stale, press `c` to jump straight into `Credentials`
- `esc` can be used to return to the landing screen immediately

## Advanced Config Workflow

`Advanced Config` opens the shell-native config editor for a single config file. It preserves comments and source entries while you edit.

### Target behavior

- if `--config` is set, the editor targets that file
- otherwise it uses the single project or user config and stops if both exist
- new files use version 2 and default to the user config path
- saves preserve the version, comments and key order, set mode `0600` and ensure `defaults.state_dir` exists
- if the file changes while you edit, reopen it before saving or resetting

### Flow

- `Target`: inspect the target file and recover from invalid YAML
- `Defaults`: edit global defaults such as `state_dir`, `archive_file`, threads, and timeout
- `Sources`: add, duplicate, delete, reorder, enable, and edit sources
- `Review`: inspect human-readable summary, validation issues, and YAML
- `Save`: write the config and show next-step guidance

### Controls

- `j/k`: move inside the active list/form
- `tab` / `shift+tab`: switch panes or toggle preview depending on step
- `enter`: edit/apply/advance
- `a`: add source
- `d`: duplicate source
- `D`: delete source
- `[` / `]`: reorder source
- `p`: toggle YAML preview in review/save
- `s`: save from review or save step
- `esc`: back, or prompt to discard unsaved changes

## SoundCloud Free DL Workflow

`SoundCloud Free DL` is a guarded capture-and-promote workflow backed by a separate feature config (`--freedl-config`, `UDL_FREEDL_CONFIG`, user `freedl.yaml`, or project `udl.freedl.yaml`).

Flow:

- if no enabled jobs exist, create or enable a Free DL job in the setup screen
- choose an enabled Free DL job and plan limit
- build a plan that streams SoundCloud rows first, then fills in local quality and Free DL availability as checks complete
- select local tracks to fetch into the job buffer directory
- build a promotion plan from successful downloads
- choose target quality, select rows to promote, and confirm
- copy originals to the configured backup directory before replacement
- write capture, promotion, and result JSON logs under the job log directory

Controls:

- `j/k`: move inside job, setup, plan, and promotion lists
- `e`: manage Free DL jobs from the job list
- `a`: add a Free DL job from the job list or setup list
- `[` / `]`: adjust the pre-plan track limit
- `l`: type the pre-plan track limit
- `u`: toggle unlimited pre-plan rows
- `space`: toggle capture or promotion rows
- `tab`: switch between Free DL setup list and form panes
- `r`: review the canonical `freedl.yaml` preview in setup
- `s`: save Free DL feature config
- `t`: cycle promotion target format
- `enter`: advance to plan, capture, confirm, or promote depending on phase
- `x`: cancel an active planning/capture/promotion phase
- `esc`: return when no active operation or confirmation is in progress

Config behavior:

- native edits save to `--freedl-config` when set, otherwise to the user `freedl.yaml`
- `./udl.freedl.yaml` remains a runtime override; the setup screen warns when that project file exists while editing the user config
- the starter job is not saveable until `source_url` is set
- macOS HypeEdit handoff opens Helium by default; `UDL_FREEDL_BROWSER_APP` overrides the browser app

## Playlists Workflow

`Playlists` manages reusable Apple Music snapshots backed by a separate `playlists.yaml` feature config.

- Opening the workflow reads only configuration and saved checksummed snapshots.
- `enter` opens the selected cached playlist.
- `j/k` moves between playlists or tracks.
- `r` is the explicit Apple Music refresh action.
- A failed or canceled refresh leaves the previous valid snapshot active.
- `f` opens the selected snapshot in the FreeDL workflow.
- `b` opens the selected snapshot in the Rekordbox workflow.
- At 80×24, detail uses a one-line summary and reserves room for the selected track and path. At 110 columns and above, the full sidebar and extended metadata layout are used.

The feature config can be selected with `--playlists-config` or `UDL_PLAYLISTS_CONFIG`; otherwise user and project config locations are merged according to the CLI config rules.

## Rekordbox Sync Workflow

`Rekordbox Sync` creates and reviews a checksummed Music.app-to-Rekordbox mirror plan before any database write.

- Rekordbox must remain closed while planning or applying.
- `udl` uses a private managed Python environment; the dependency screen can install or repair `pyrekordbox`.
- Plans match tracks by normalized local path and retain every source row for review.
- Missing, ambiguous, and duplicate rows appear in an `Apply Blockers` section with playlist, artist, title, and path.
- A track listed twice in the same source playlist is reported as `duplicate_path`; v1 mirrors each track once and refuses the plan instead.
- Incomplete plans are fail-closed and cannot write a partial mirror.
- `d` toggles dry-run from review/done states.
- `enter` advances only when the plan passes apply validation.
- A real apply revalidates the unchanged plan and current Rekordbox state, writes a full backup, and then replaces membership.
- The default backup root is `~/Music/udl-rekordbox-backups`. CLI apply precedence is `--backup-dir`, plan value, then config/default.
- After a verified apply, udl keeps the five newest automatic backups in the selected backup root.
- The SHA-256 plan checksum detects plan modification; it does not authenticate who created the plan.

Folder mappings and reusable destinations live in the separate `rekordbox.yaml` feature config selected by `--rekordbox-config` or `UDL_REKORDBOX_CONFIG`. The TUI can create, edit, and delete folder mappings atomically without rewriting `udl.yaml`.

## Current Limitations

- `version`, `validate`, and low-level `init` are not exposed on the public TUI home screen.
- `sync` output style controls (`progress`, `preflight-summary`, `track-status`) are not currently configurable from TUI.
- Workflow sidebar/top-nav switching is not active yet; use `esc` to return to the landing screen first.
- The config editor rewrites canonical YAML; it does not preserve hand-written comments or original layout.

## Song file confirmations

Sync asks before removing a local song whose track left its SoundCloud source
or Spotify playlist. The prompt shows each file path and the reason for
removal. SoundCloud verifies the full listing against SoundCloud's own playlist
track IDs or the source's track count, even when the plan shows only the first
few tracks. If Sync cannot verify complete membership, it warns and offers no
removals. For signed-in likes, tracks, and playlists, Sync checks the full list
against SoundCloud using the same OAuth token as scdl. If scdl runs, its
downloader must also report a successful SoundCloud sign-in. Unsupported
sign-in settings, missing pages, or differing track IDs prevent removals.
Spotify checks departures against complete playlist membership and
keeps entries it cannot verify. Regular SoundCloud downloads use a per-source
staging directory inside the source target folder. A retained staging directory blocks that source before
preflight. Move or delete the retained files and remove the staging directory
before retrying that source. If a filename already exists,
Sync keeps it and adds the new download under a numbered filename. Append-only
sources only add tracks.

Apply Promotion asks before replacing files and lists the selected library
paths. Promotion skips files inside append-only source folders, including
when accessed through a symlink. Press `y` to approve the listed changes, or
`Enter` to keep the files.
Declined sync removals stay in state so the next run can ask again. The TUI
shows kept files in the result. It exits with code 5 when a successful run kept
files, or with the failure status if a sync or promotion failed.

The same confirmation applies to `udl sync` and `udl promote-freedl --apply`
at an interactive terminal. In a CLI run without a terminal on stdin, or with
`--no-input` or `--json`, udl keeps the files, reports them in the summary, and returns
exit code 5 if the rest of the run succeeded. With `--write-dir --overwrite`,
promotion still asks before replacing existing outputs. A new output can be
published without a prompt. There is no option to approve the prompt in advance.
