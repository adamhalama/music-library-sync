# udl-recent-likes

Choose recent SoundCloud Likes from one guest page, newest first. The default
single-track command saves one file in a private folder. The opt-in
[batch command](#save-a-batch-to-the-likes-library) saves confirmed tracks in
the Mac library and appends their paths and IDs to the normal download history.
Neither command starts playback, imports to Rekordbox or runs a server sync.

It works as a guest. It uses no login, cookies, saved credentials or proxy
settings. By default it downloads only original files that SoundCloud offers
through its official download endpoint, and never saves a stream. The opt-in
[scdl mode](#scdl-mode) saves public streams instead.

## Single-track commands

The arguments must be exactly these, in this order:

```sh
udl-recent-likes --config /absolute/config.json library discover soundcloud-likes --recent-one
udl-recent-likes --config /absolute/config.json library publish soundcloud-likes --selection-stdin --recent-one
```

Build it with `go build -o udl-recent-likes ./cmd/udl-recent-likes`. `publish`
needs `ffmpeg` and `ffprobe` on `PATH`, and scdl mode also needs `scdl`.

Exit codes are 0 for success, 1 for a refusal or failure, 2 for invalid usage
or selection, 3 for an invalid configuration, and 130 for an interruption.

### Discover

Reads the newest page of up to 100 Likes and prints one JSON object per line:

```json
{"type":"row","sourceId":"soundcloud-likes","soundcloudId":"900007","position":1,"title":"Tone","artist":"Artist","durationMs":180000,"status":"new"}
{"type":"complete","sourceId":"soundcloud-likes","count":1,"revision":"<64 hex digits>"}
```

Nothing is printed unless the whole page is valid. Rows cover the tracks liked
after the cutoff track, newest first:

| Status | Meaning |
| --- | --- |
| `new` | Can be selected. |
| `long` | `duration` or `full_duration` is over 20 minutes. Exactly 20 minutes is allowed. |
| `unknown` | No official download (in scdl mode, no full public stream), a blocked track, a preview, no usable length or title, a library file with the same name or provider ID, or a holding folder that has been used. |

Playlists, tracks in the download history, the cutoff track and everything
older have no row. `position` numbers the visible rows from 1. The revision
covers the real positions of all entries on the page, the configuration, the
history records and the visible statuses, so a change to any of them requires a
new discovery.

If SoundCloud provides `full_duration`, it must be positive and within one second
of `duration`. A larger difference counts as a preview.

In the default mode, discovery relies on the download flags in the listing. SoundCloud can still
refuse guests when the download is requested. In that case nothing is
transferred and the holding folder stays unused.

### Publish

Send one object on stdin and close it:

```json
{"revision":"<revision from discover>","ids":["900007"]}
```

Under the source's normal lock, `publish` reads the page again, compares the
revision, looks the track up by its address, and checks the history a second
time. It then writes a permanent claim, downloads the file, decodes all of it,
compares its length with SoundCloud's (within 3 seconds), and saves it without
replacing anything. Only then does it print:

```json
{"sourceId":"soundcloud-likes","tracks":[{"soundcloudId":"900007","position":1,"title":"Tone","artist":"Artist","outcome":"new","publication":"published","playback":"unavailable","sha256":"<file digest>"}]}
```

Progress is written to stderr as `progress` events with the phases `starting`,
`downloading` and `finished`. Other stderr lines are plain diagnostics.

MP3, FLAC, WAV, AIFF and M4A (AAC or ALAC) files are supported.

## scdl mode

With `"transferMode": "scdl"`, `publish` saves the track with `scdl`, through the
same adapter and checks that `udl` uses for a single SoundCloud Like. It needs
`scdl` 3.0.0 or later on `PATH`, or its path in `UDL_SCDL_BIN`.

A track is `new` in this mode only if SoundCloud states that it is streamable,
public and finished, reports `ALLOW` or `MONETIZE`, and provides a `full_duration`
that matches `duration` within one second. The uploader can disable original-file
downloads and still offer a full stream. All other rules, such as
one selection, the cutoff, the 20 minute limit, the history, the lock and the
revision, stay the same. The mode is part of the revision.

- `scdl` gets the address `https://api.soundcloud.com/tracks/<id>`, never a
  playlist or a link outside SoundCloud. It checks the ID and refuses previews
  before it requests media. The ID that it reports for the saved file is checked
  again.
- `scdl` runs in `scdl.partial` in the holding folder, with its own empty `HOME`,
  XDG folders, state and archive, and with the guest client ID that `publish`
  uses. Of the environment, it keeps only `PATH` and `UDL_SCDL_BIN`. The keychain
  and `scdl.cfg` are not read.
- The claim is written immediately before `scdl` starts. A missing or
  incompatible `scdl` is reported earlier and does not use the holding folder.
- `scdl.partial` is removed after a success, a failure or an interruption. It
  remains only if the tool itself is killed. The source then stays locked until
  `scdl` exits.
- The saved file is what `scdl` produces, normally AAC in M4A or MP3, with the
  tags and cover it adds. It is decoded and compared with the length as usual.
- Errors contain the exit code of `scdl`, but not its output, which can contain
  signed addresses. In the `finished` event, `totalBytes` is missing if the last
  observed size differs from the final size.

If SoundCloud offers a track only in encrypted formats, discovery still lists it
as `new`. `scdl` then fails, and the holding folder has been used.

## Single-track holding folder

| File | Meaning |
| --- | --- |
| `soundcloud-<id>.<ext>` | The verified file. |
| `claim.json` | A transfer was started. It is never removed. |
| `receipt.json` | The transfer succeeded. It holds the printed result. |
| `transfer.part` | An unverified file from a failed or interrupted transfer in the default mode. |
| `scdl.partial` | The scratch folder of a running or killed transfer in scdl mode. |

One holding folder permits one transfer. After a success, a failure or an
interruption, the tool refuses to transfer anything else into it, because it
cannot prove that a repeat is safe. Look at the files before you decide what to
do. A new empty folder permits a new transfer and does not know what an earlier
folder contains.

## Configuration

The file must be private (`chmod 600`) and outside the holding folder. All keys
shown below are required, and unknown or repeated keys are refused. Paths must be absolute,
without symlinks, and spelled as they are on disk.

```json
{
  "version": 1,
  "profileUrl": "https://soundcloud.com/example-listener",
  "userId": "4242",
  "cutoffTrackId": "900005",
  "holdingDir": "/Users/example/Private/recent-like",
  "history": {
    "stateFile": "/Users/example/.local/state/udl/soundcloud-likes.scdl",
    "archiveFile": "/Users/example/.local/state/udl/archive.txt",
    "verifiedRecord": false,
    "approvalFiles": [],
    "libraryRoots": ["/Users/example/Music/Library"]
  }
}
```

| Key | Value |
| --- | --- |
| `version` | `1`. |
| `profileUrl` | Public profile address, spelled as SoundCloud reports it. |
| `userId` | Numeric ID of the same profile, in quotes. The two are checked against each other. |
| `cutoffTrackId` | Numeric ID of a liked track, in quotes. It must appear exactly once on the newest page. Only later Likes are considered. |
| `holdingDir` | Existing empty folder with mode `700`, separate from the library and all history folders. |
| `transferMode` | Omit it for original files only, or use `"scdl"` for [scdl mode](#scdl-mode), which does not allow `%`, `$`, a backslash or control characters in `holdingDir`. |
| `maxPages` | Optional integer from `1` to `20`, for batch mode with `"transferMode": "scdl"` only. Omit it or use `0` to read only the newest page of up to 100 Likes. Higher values read consecutive Likes pages for the same guest profile until `cutoffTrackId` is found or the page limit is reached. |
| `history.stateFile` | The source's real `.scdl` file. Every ID in it counts as downloaded, even without a path or a verified record. |
| `history.archiveFile` | The source's yt-dlp archive, or `""` if it has none. |
| `history.verifiedRecord` | `true` if `<stateFile>.verified.json` must exist. If the file exists, it is always checked. Its pending files count as downloaded. |
| `history.approvalFiles` | Likes approvals kept in other folders. `<stateFile>.*.approval.json` files are found automatically. Approved tracks count as downloaded. |
| `history.libraryRoots` | Library folders to search for existing files. Links to folders outside this list are refused. |

A record that is missing, empty, damaged or from another profile stops both
commands, and so does a library without music files or with an unfinished
download. In single-track mode the only entry the tool can add beside the normal state is the lock
file `<stateFile>.lock`, which is the lock that `udl` uses.

## Save a batch to the Likes library

Use a separate private configuration. Set `"batch": true`,
`"transferMode": "scdl"` and `"verifiedRecord": false`. Batch mode refuses
sources with `"verifiedRecord": true` or any paired `<stateFile>.verified.json`
path (including symlinks) before transfer or recovery; single-track mode is
unaffected. Supply a new private `holdingDir`, exactly one existing library
root and both existing history files. Keep this folder for subsequent runs.
Optional `priorHoldingDir` points to a successful single-track folder. If its
track is selected, the worker verifies the receipt, bytes and duration and
reuses the saved audio. Leave that folder intact.

```sh
udl-recent-likes --config /absolute/batch.json library discover soundcloud-likes --recent-batch
udl-recent-likes --config /absolute/batch.json library publish soundcloud-likes --selection-stdin --recent-batch
```

By default, discovery checks the latest page of up to 100 Likes and requires
the configured `cutoffTrackId` to appear on that page. To cover gaps larger
than 100 Likes, set `"maxPages"` (an integer from `1` to `20`) in the batch
configuration; omitting it or setting `0` keeps the single-page default of `1`.
When `maxPages` is greater than `1`, discovery and publication follow
SoundCloud's Likes pagination only for the same guest profile and user ID until
the exact configured `cutoffTrackId` is found or `maxPages` is reached.
Malformed, unexpected, repeated, cyclic, ambiguous or changing pages and
missing cutoffs are refused.

Discovery skips playlists and history IDs, numbers the visible rows densely
from 1 newest first across all traversed pages, and leaves skipped or
unselected tracks available on subsequent runs without moving the cutoff.
Review the rows and pass the revision and the unique IDs of the chosen `new`
rows on stdin. The revision covers the configuration, history, every observed
slot across the traversed pages and the visible rows. Publication rechecks the
listing and the selected tracks under the source lock; a changed listing
requires a fresh selection.

The worker records the selection under `holdingDir/batch/selections` before
transferring tracks oldest first. Each commit intent is bound to its exact
durable selection record, configuration and row metadata. On macOS and Linux it
checks for at least 1 GiB free on the holding and library volumes before each
track. Each successful save creates an independent library file without
overwriting an existing file, then appends the absolute path to the scdl state
and the ID to the archive. Keep room for private copies as well as library files.

The result lists selected tracks newest first, including any failed rows.
A partial result exits successfully. Check each outcome before reporting a
save. To retry a failed transfer, discover again and confirm the failed IDs.
If a transfer wrote its verified audio and receipt under
`holdingDir/transfers/<id>` before a commit intent existed, a fresh discovery
offers it as `new` and an explicit publish reuses the verified audio without a
new transfer. Incomplete claims stay blocked as `unknown` and tampered files
are refused.

If a commit intent is pending after an interruption, `--recent-batch discover`
stays read-only and offline: it validates the pending intent, bound selection,
holding audio and live state, and offers only the interrupted track at position
1 (titled `Finish interrupted save · <title>`) with a stable recovery-only
revision. Only `--recent-batch publish` with that exact recovery revision and
that single track ID can finish the pending commit under the source lock; it
performs no network or media transfer and returns a standard one-track result
at position 1. Stale or unrelated approvals and conflicting evidence fail
closed. Unlinked preparation debris (`pending.tmp` without `pending.json`) is
left untouched by read-only discovery and cleaned only after a confirmed
publish passes validation.

## Offline test build

Run this from the repository to build a standalone fixture in a new directory.

```sh
go run ./internal/recentlikes/testdata/offline /absolute/new-directory
```

It prints the paths of the executable and `config.json`. The synthetic listing
has rows for `900009` (`unknown`), `900007` (`new`) and `900006` (`long`).
Publishing `900007` saves a generated WAV file. Replace the `holding` folder
with an empty one of mode `700` to repeat the test. `provider/requests.log`
lists every simulated request. Edit `provider/likes.json` between the two
commands to test a changed listing.

`config-scdl.json` uses scdl mode and the folder `holding-scdl`. There, the
stream-only track `900009` is `new` too. Both eligible tracks use the generated
WAV. The offline executable pins a local scdl simulator in `provider/scdl` and
ignores any installed scdl or inherited `UDL_SCDL_BIN`. This exercises the
adapter and file checks without testing SoundCloud or real stream extraction.

The build uses a Go overlay to replace `internal/recentlikes/transport.go`. Use
the generated executable with these fixtures. The normal executable uses live
addresses and has no option for changing them.

## Deliver confirmed batches to a Mac

Use a private batch history and a dedicated, initially empty library root
outside any directory where a mirror can delete files. To check for copies in
a previous library, set `history.existingLibrary` to that separate, populated
directory. Keep the prior history as the starting point. The worker checks
that library for conflicts without publishing to it.

The following commands use the same source lock as publication. Run them
as the worker account through a trusted transport. None contacts SoundCloud.

```sh
udl-recent-likes --config "$config" handoff manifest
udl-recent-likes --config "$config" handoff catalog
udl-recent-likes --config "$config" handoff file "$id" "$sha256" > "$new_temporary_file"
udl-recent-likes --config "$config" handoff ack < "$receipt"
```

The manifest keeps every frozen batch, including failed selections. Only
committed files with matching history can be read. The catalog adds track
labels and Mac receipts for the private Studio indexer. A file request takes
a provider ID and the expected digest. The receiver checks the size and
digest again before placing the file. The Mac acknowledges receipt first and
adds the imported row's UUID digest after a guarded import. See the
[Mac helper](../../deploy/phone-likes/MAC.md) and
[import and recovery guide](../../docs/recent-import.md).
