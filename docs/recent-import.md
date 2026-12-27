# Import a recent window of Likes

`udl rekordbox import-likes --recent-manifest` imports SoundCloud Likes that a
Mac helper prepared in batches and copied into the music folder. It reserves a
Date Added for every selected Like first, including the ones whose download
failed, so a late track still lands in its place.

It uses the same date reservations, checks and backup as
[`--approval`](../readme.md#import-approved-likes-at-reserved-dates).

## Commands

```bash
# Preview. Writes nothing; Rekordbox may be open.
udl --dry-run --json rekordbox import-likes --recent-manifest /private/path/recent.json --analyse

# Import, analyse and print the result as JSON.
udl rekordbox import-likes --recent-manifest /private/path/recent.json --analyse --force --json
```

| Flag | Meaning |
| --- | --- |
| `--recent-manifest FILE` | The helper's manifest. Cannot be combined with `--approval`, `--skip` or `--restore`. |
| `--analyse` | Also analyse this manifest's imported tracks that have no analysis yet. Needs `--recent-manifest`. |
| `--force` | Write without a confirmation. Required without a terminal if the run has changes or uses `--analyse`. |
| `--json` | Print one JSON object on stdout. Errors go to stderr. |

The source ID must be `soundcloud-likes`. The music folder, Rekordbox library
and backup folder come from the configuration. Rekordbox and RBxport must be
closed for a run that writes. Analysis finds `udl-rbl-analyse` through
`UDL_RBL_ANALYSE`, next to `udl`, or in `PATH`.

## Manifest

```json
{
  "version": 1,
  "sourceId": "soundcloud-likes",
  "url": "https://soundcloud.com/example/likes",
  "library": "/absolute/server/path",
  "batches": [
    {
      "revision": "<64 lowercase hex digits>",
      "selected": [{"soundcloudId": "123", "position": 2}],
      "window": ["456", "123"]
    }
  ],
  "files": {
    "123": {"path": "one.mp3", "size": 123, "sha256": "<64 lowercase hex digits>"}
  }
}
```

The file must be a regular file, not a symlink, with no group or world
permissions (`chmod 600`). Replace it atomically. Unknown fields are refused.

- `url` must equal the source's configured Likes address exactly.
- `library` is the server's library path. It must stay the same across runs and
  match any approval already reserved for this Rekordbox library.
- `batches` lists every prepared batch, in the order they were prepared. Keep
  old batches in the file. A new batch must follow all earlier ones.
- `selected` lists every chosen Like, newest first, including failed downloads.
  `position` is the row number in the visible listing and must increase.
- `window` is optional and belongs to its batch. It lists the inspected Likes,
  newest first, including tracks that were already known, and must contain every
  selected Like in the same order. `position` is not an index into it.
- `files` lists only files that are complete in `target_dir`. Each `path` is a
  plain `.mp3`, `.m4a`, `.flac`, `.wav` or `.aiff` file name, and each ID must be
  selected in a batch. Leave out a Like whose file has not arrived.

A batch is identified by its source, URL, library, revision and selection. A
repeated batch keeps its first dates. Adding `window` later does not change it.

## What a run does

1. New batches get their dates in manifest order, oldest Like first within each
   batch. A Like that an earlier batch reserved keeps that date.
2. Each delivered file is checked against its size and digest, then imported at
   its date with a random UUID saved beforehand. Existing rows never change.
3. With `--analyse`, only the tracks that qualify for a receipt are analysed.
   Tracks that already have an analysis, or whose analysis is locked, are skipped.

Without `--recent-manifest`, `import-likes` handles approvals only. A recent run
never imports a Like reserved by an approval. It does not read or change the
source's `.scdl` state, its archive or its `.verified.json` file.

A Like is reported but gets no new date if it is already in the collection, or
if its batch's `window` or another known order shows that it is older than a Like
that already has a date. This includes an older Like selected only in a later
batch. Without `window`, udl cannot detect that case and dates the Like as new.
Rekordbox tracks without a known SoundCloud ID are kept before the new dates,
with a warning.

## JSON result

```json
{
  "applied": true,
  "imported": 1,
  "backup_path": "/path/to/backup",
  "receipts": [
    {
      "soundcloudId": "123",
      "sha256": "<file digest>",
      "size": 123,
      "path": "/Users/example/Music/likes/one.mp3",
      "contentKey": "<64 lowercase hex digits>"
    }
  ],
  "analysis": {"status": "complete", "tracks": []},
  "plan": {"rows": []}
}
```

`receipts` covers every imported Like in the manifest's batches, not only the
ones added by this run, so a lost reply can be fetched again. `contentKey` is the
SHA-256 of the row's exact UUID text, in lowercase hex. An imported track whose
file has changed since, for example after a tag edit, gets a warning in
`plan.warnings` instead of a receipt.

`plan.rows` holds each Like's outcome: `import`, `recover`, `imported`,
`waiting`, `skipped`, `refused` or `not_reserved`. `backup_prune` appears after
old backups were pruned. A dry run prints `dry_run`, `plan` and the receipts of
tracks that were already imported.

`analysis` appears only with `--analyse` on a real run:

| `status` | Meaning |
| --- | --- |
| `complete` | Every track is analysed or was skipped. |
| `incomplete` | Some tracks failed. See `tracks`. |
| `failed` | Analysis stopped, see `error`. The import and its receipts are valid. |
| `aborted` | A track could not be restored. `receipts` is empty. Restore the backup in `backup_path` before continuing. |

| Exit code | Meaning |
| --- | --- |
| `0` | No problem. Likes can still be `waiting`. |
| `5` | The JSON is complete, but a Like is `refused` or `not_reserved`, or analysis is `incomplete` or `failed`. |
| `1` | The run failed. JSON is printed only for an `aborted` analysis. |
| `2`, `3` | Wrong flags or configuration. |

A Like that cannot get a date returns exit code `5` on every run. Read the
receipts from the JSON even then.

## Retry

If analysis returned `aborted`, stop and restore its backup first. Otherwise
close Rekordbox and RBxport and rerun the same command. After a crash the
writer can refuse to open a database with a journal, WAL or shared memory
sidecar. Preserve the database and all sidecars together. Never remove the
sidecars by hand. Let Rekordbox recover the database by opening and closing
it cleanly, then retry. If recovery fails, stop and check the backup.

- If the import was interrupted, the run finds the rows it had already added by
  their saved UUIDs and adds the rest at their reserved dates.
- If analysis was interrupted, `--analyse` analyses the tracks that still lack
  one. It makes its own backup first if the run imported nothing. Files left by
  a killed analysis are replaced only if Rekordbox records no analysis for that
  track.
- If nothing is left to do, the run writes nothing to Rekordbox and returns the
  receipts again.
