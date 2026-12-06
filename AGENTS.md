# AGENTS.md — Working Effectively In This Repo

## Project Overview
- `update-downloads` is a Go CLI (`udl`) that orchestrates music sync workflows from source URLs into local libraries with deterministic, source-by-source execution.
- Core runtime stays in Go (config loading/validation, preflight planning, retries, logging, and UX), while v1 download engines remain external adapters (`scdl`, `spotdl`).
- Primary workflows are `init`, `validate`, `doctor`, and `sync`, with YAML config + state/archive files used to track known tracks, detect gaps, and control break/scan behavior.


## Commit & Pull Request Guidelines
- Use short, imperative prefixes for both commit messages and PR titles: `feat:`, `fix:`, `test:`,`menu:`, `settings:`, `docs:`, `chore:`, `refactor:`.
- Keep commit/PR titles concise, present tense, and without a trailing period. Example: `test: cover scdl binary selection fallback`.
- PRs should include a brief summary, linked issue/ticket (if any), terminal output snippet or short clip for CLI UX/output changes, and the exact validation commands run (for example: `go test ./...`, `go vet ./...`, `go test -race ./...`, plus any manual `udl ...` checks).


## Security & Configuration Tips
- Keep GitHub App secrets/private key out of the repo; tokens live in Keychain. 

If you encounter a violation in the repo or in a proposed change, explicitly call it out and propose a safer alternative.
Do not quietly change security-sensitive behavior. Call it out.


## A Note To The Agent

We are building this together. When you learn something non-obvious, add it here so future changes go faster.
- As of Spotify Web API changes (Feb 2026), upstream `spotdl` `4.4.3` can fail on playlist metadata (`/playlists/{id}/tracks` 403) and missing artist fields (for example `genres`). A patched build from PR #2610 commit `27f3a0e33174170cbeebbcc0738ceb41a9baf947` works in local validation.
- If Spotify retries run with `--headless`, OAuth stays in manual copy/paste mode; removing `--headless` on the retry allows browser-led auth and is much clearer for interactive `udl sync` flows.
- `bambanah` `deemix-cli@0.1.0` can print a Spotify plugin stack trace (for example `TypeError: Cannot read properties of undefined (reading 'error')`) while still exiting `0`; `udl` must treat this as failure to avoid false-positive source success/state writes.
- For Spotify playlist sources run with `--no-preflight`, `udl` now enumerates tracks from the public playlist page and executes per-track (instead of passing the whole playlist URL once), so deemix cache priming still applies.
- Spotify state file format supports v2 metadata lines (`<id>\ttitle=...\tpath=...`) and remains backward-compatible with v1 ID-only lines; v2 metadata improves local-file detection when Spotify preflight metadata is sparse (for example HTML fallback).
- Shell-based subprocess tests can buffer stdout unexpectedly; for deterministic rate-limit guard tests, emit the trigger line on stderr so `SubprocessRunner` observers see it immediately.
- pyrekordbox `db6.tables.datetime_to_str` drops second precision when `datetime.microsecond == 0` (stores `YYYY-MM-DD HH:MM +00:00`); when writing `djmdContent.created_at` for deterministic Date Added ordering, always use non-zero microseconds (for example `.900000`) so seconds survive serialization.
- Public macOS releases now ship `udl` only; Homebrew installs `scdl` and `yt-dlp` as external dependencies, and tarball installs rely on `doctor` / TUI repair guidance when those tools are missing.
- Standalone playlist snapshots are cache-first and never refresh on open; Apple Music is read only after an explicit refresh, and failed or canceled refreshes must preserve the previous valid snapshot.
- scdl uses udl's thumbnail and metadata defaults only when no nested `--yt-dlp-args` is present. Keep an existing `--yt-dlp-args --no-overwrites` pair intact on config edits and migrations. Rebuilding the arguments from TUI controls can silently drop flags during unrelated edits.
- Masked credential editors must keep the existing secret outside the editable buffer. Preloading a masked buffer causes a pasted replacement to append to the old secret (an ARL becomes two identical 192-character halves) while the UI makes the duplication invisible.
- Interactive plan rebuilds cross the engine/TUI channel boundary; when a selector changes a per-source option such as the Spotify plan window, update both the engine request and the TUI interaction's copied per-source state before rendering the rebuilt rows.
- Rekordbox process detection matches executable names containing `rekordbox` or `rbxport`; when building a temporary validation binary, name it `udl` or another neutral name so the safety guard does not mistake the validator for the Rekordbox application.
- Spotify client-credentials tokens get 403 on `/v1/playlists/{id}/tracks` but still read `/v1/tracks/{id}` (including `external_ids.isrc`). The public `open.spotify.com/playlist/{id}` page lists only the first 30 tracks, and `open.spotify.com/embed/playlist/{id}` lists only the first 100 in `__NEXT_DATA__` with no total count. The embed payload's anonymous `settings.session.accessToken` reads `spclient.wg.spotify.com/playlist/v2/playlist/{id}?from=N&length=M` (JSON with `Accept: application/json`): every track URI in stored order with an added timestamp and the full `length`, but no titles. The same token gets `429 QUOTA_EXCEEDED` on `api.spotify.com`.
- deemix's Spotify plugin can map a Spotify link to an unrelated Deezer track (seen: Cleric "Solar Fields" downloaded as Tobiahs "Alone") or report "Track unavailable on Deezer" when the primed cache lacks an ISRC. `udl` now resolves Spotify ID -> ISRC -> `api.deezer.com/2.0/track/isrc:<ISRC>` and passes deemix a `deezer.com/track/<id>` URL; Deezer error code 800 means no track with that ISRC.
- `udl doctor` only checks that a Deezer ARL exists, not that it is valid; an expired ARL shows up at sync time as deemix printing `Enter your ARL:`. Never log out of the Deezer web session an ARL came from, because logging out invalidates that ARL.
- RBxport (open source, chrisle/rbxport) can only be driven through AppleScript, and that interface cannot import files into the collection or set Date Added (read-only). `udl rekordbox import-source` therefore writes through the pyrekordbox bridge, and the process guard treats RBxport like Rekordbox: both write `master.db`, so both must be closed before a write.
- Date Added is two columns: `djmdContent.StockDate` (local `YYYY-MM-DD`, what the column shows) and `created_at` (UTC, millisecond precision, `YYYY-MM-DD HH:MM:SS.mmm +00:00`). Rekordbox orders within a day by `created_at`; RBxport sorts by `StockDate` only and breaks ties by SQLite row order, which udl cannot change for existing rows.
- pyrekordbox `add_content`/`add_artist` create rows with integer primary keys while rows loaded from the DB have text keys; a flush that updates both kinds of one table (commit's USN bump touches every changed row) fails with "Could not sort objects by primary key". Create `djmdContent` rows with `str` IDs, as Rekordbox does.
- The process guard matches executable names, not full `ps` paths: a worktree path such as `feat-rekordbox-...` contains "rekordbox" and used to make any binary built inside it look like Rekordbox.
- `VerifyPlanChecksum` re-marshals the parsed `playlistsync.Plan`, so any new plan field must be `omitempty` (or the plan version bumped): an always-emitted field changes the JSON of plans written by older builds and makes them fail with an opaque "plan checksum mismatch" instead of a regenerate hint.
- SoundCloud oldest-first ordering depends on URL kind: user streams (likes, tracks, reposts) enumerate newest-added first, while sets/playlists enumerate earliest-added position first; use the shared `OrderSoundCloudTracks` rule for sync, TUI, and imports.
- scdl 3.0.9 takes `[scdl] client_id` from `$XDG_CONFIG_HOME/scdl/scdl.cfg` and stores that ID in yt-dlp’s cache. When supplying a managed ID, isolate both the config and cache.
- scdl 3.0.4 `--sync` removes every state-listed file that is absent from the current remote enumeration and rewrites the sync file; its yt-dlp archive entries are separate and can remain. Append-only runs must isolate scdl's sync/archive files and publish only new files.
- yt-dlp flat output for private SoundCloud set tracks can provide IDs and URLs while title is `NA`; import planning must match by ID and use local file tags for imported names. A user `/sets` URL lists playlists newest first, unlike a specific `/sets/<slug>` playlist, whose entries follow position order.
- Rekordbox can store a symlink alias while SoundCloud state records the resolved path. Resolve the existing parent even for a missing track so its row still counts toward the newest Date Added in both inspect and apply.
- SQLCipher `mode=ro` can still create or change WAL/SHM sidecars; Rekordbox analysis planning snapshots `master.db` plus its WAL into a temporary file before opening it read-only, leaving the selected library untouched.
- pyrekordbox `commit(autoinc=False)` still performs ORM/session bookkeeping; the analysis bridge commits its underlying SQLAlchemy session directly after assigning RBxport-compatible `rb_local_usn` and `agentRegistry` values in the same transaction.
- The `--allow-running-on-copy` guard checks the default library, Rekordbox Agent's `storage/options.json` `db-path`, and the `masterDbDirectory` XML value in `rekordbox6/rekordbox3.settings`. It resolves symlinks and shared `master.db`/`share` entries before allowing a write.
- Source import with `--analyse` reuses its pre-import backup for analysis. Check for symlinked `master.db` and `share` before taking that backup so it contains the files needed for recovery.
- Rekordbox stores cue aggregates in `contentCue.Cues` as JSON text. A snapshot can normalize formatting and object key order while preserving cue array order. A cue writer can update `djmdCue` independently of that aggregate.
- SoundCloud flat yt-dlp listings lack duration. Probe only new tracks selected for the run. Full scdl syncs keep the full listing for removal reconciliation and rely on yt-dlp's duration filter. Ordered selections, append-only, and Free DL can omit oversized tracks before execution. yt-dlp ORs separate match filters, so combine the duration limit with each custom expression using `&`.
- scdl 3.0.9 can raise `ExistingVideoReached` before rewriting its sync file when `--break-on-existing` fires, even after writing new IDs to the yt-dlp archive. On the next preflight, archive-only entries require a local title match to count as existing. For a repeatable break-on-existing check, seed a sync-state line with the exact path to a local file.
- After a SoundCloud duration lookup fails in preflight, use the execution sync state and yt-dlp archive together to identify new IDs that still need a duration retry. Ordered and append-only runs can write to staged paths.
- spotDL writes the Spotify URL in MP3 ID3 `WOAS` (which ffprobe omits) and the ISRC in `TSRC`. The comment typically carries the download URL. Its sync JSON includes `song_id`, `isrc`, and duration in seconds.
- Source locking and stage recovery must resolve the same state-file symlinks. Otherwise recovery through a second alias can discard an active download while the first process holds its lock.
- scdl can record the pre-remux filename in `--sync` state and skip its state rewrite on a graceful break-on-existing stop. Ordinary staged runs use yt-dlp's private `after_move` report to record the final media path after publication.
- scdl 3.0.9 rewrites its config even on ordinary reads. Run it with a private XDG config and pin both staged name templates from the original config or explicit arguments. A relative XDG_CONFIG_HOME is relative to the scdl working directory.
- Go's exec context watcher stops when the process leader exits, even if a descendant holds its output pipes open. Start the process-group cancellation watcher after Start and keep it active until Wait drains the pipes.
- scdl 3.0.9 takes its SoundCloud token from `--auth-token` or `[scdl] auth_token` in `$XDG_CONFIG_HOME/scdl/scdl.cfg` (defaults to `~/.config/scdl/scdl.cfg` when XDG_CONFIG_HOME is unset). Its debug output can print the token as a yt-dlp password.
- yt-dlp can continue as a guest after rejecting a SoundCloud OAuth token. Confirmed removals for a signed-in source require a complete ordered match against authenticated membership and a positive yt-dlp sign-in message if scdl ran.
- Signed-in SoundCloud lookups share scdl's resolved OAuth identity. The Python downloader entry points receive it through an inherited pipe. Only the extractor's successful login writes the private proof marker. yt-dlp's urllib redirect handler can forward authorization headers, so the signed-in transport blocks credential-bearing redirects and removes OAuth from offsite thumbnail requests.
- A finalized scdl stage keeps the staged hard link and its numbered destination record until the live state and archive both commit. Resume a journaled publication before applying the older incomplete-stage cleanup rules.
- A completed SoundCloud stage may already be missing its staged links or some journal files. Keep the root cleanup marker until the other stage entries are gone so recovery can discard the remainder without replaying it.
- scdl can swallow yt-dlp's selection error and exit successfully. The private stage marker records a mismatch independently of the process exit code and the completion report.
- Python adds an executable yt-dlp zip to its module search path after sitecustomize runs. The sign-in bootstrap makes the selected launcher archive importable before installing the transport guard.
- A successful deemix exit can leave zero-byte media or just lyrics. Publishing an empty file both claims success and blocks a later no-overwrite retry. Keep sidecars staged until nonempty media publishes. For older Spotify records, check MP3 WOAS before relying on filenames, which often differ from the saved artist and title.
- GNU `ln` treats an existing directory as a destination directory even without `-f`. The SSH transfer uses `ln -T` so a destination that becomes a directory cannot redirect publication into it.
- The two-folder harness must wait for the CLI confirmation prompt before sending input on its pseudo-terminal. The CLI's startup terminal query can consume a prewritten answer.
- On case-insensitive macOS volumes, a successful stat does not establish a path's spelling. Library deletion compares every component below the root with the bytes returned by directory enumeration.
