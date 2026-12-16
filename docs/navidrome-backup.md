# Off-server Navidrome backups

Music sync leaves stars, play counts and playlists in Navidrome's database.
Nightly snapshots on the server help with local mistakes. Keep a weekly copy on
a different machine so a lost server does not take those snapshots with it.
A weekly schedule can lose up to a week of activity, longer after missed runs.

## Before scheduling

Use current udl on macOS or Linux, OpenSSH and a current SQLite 3 CLI. Use a
dedicated SSH config alias with a restricted key, IdentitiesOnly, a host key
verified out of band and the server's forced-command gate. Test only with
permission to create a server backup. The fixed command `udl-mirror export-db`
creates a fresh, checked SQLite snapshot and can rotate server exports. It
streams a JSON header and the snapshot over a fresh SSH connection.
Keep both clocks synchronized. The snapshot must be created during the
request, allowing five minutes of clock skew. Never copy a live database,
WAL or shared memory file. A server with only nightly files needs the gate
before this command can work.

1. Keep all existing backups, settings and the previous schedule intact while
   choosing a **new**, dedicated, local directory on encrypted storage. The
   database contains private account information. Use one directory per server,
   mode 0700, outside music sync. The filesystem must support locks and hard links.
2. With the destination approved, substitute the restricted alias and absolute
   paths below. No legacy configuration or executable is needed.

   ```sh
   udl navidrome export-db --ssh-target backup-alias --out /absolute/private/backups
   udl navidrome status --out /absolute/private/backups
   ```

3. Rehearse the restore below. Only after success and separate rollout approval,
   replace the old weekly job's ProgramArguments with the absolute current udl
   path and each export argument above as its own string. Keep the existing
   Sunday 11:00 local launchd schedule (StartCalendarInterval with Weekday 0,
   Hour 11, Minute 0). Ensure ssh and sqlite3 are on the job's PATH. Check the
   job's exit status and offline status after the first scheduled run. Preserve
   previous copies separately even after cutover. If the replacement fails,
   pause it, retain the old copies and retry manually.

## Monitoring and retry

Run the offline status command independently after each expected run. Alert
on nonzero exit from either command and compare the reported UTC snapshot time
with the expected run. Status verifies the newest copy and fails for missing,
invalid or stale copies (14 days), or an unfinished attempt even with a recent
good copy. A job that never starts or cannot write its attempt marker needs
scheduler monitoring. Status cannot distinguish an active transfer from a
failed one. Neither command prints the gate's response text or SSH diagnostics.

On timeout, check connectivity, the restricted alias and pinned host key,
then rerun the same export. Check disk space, sqlite3 and the gate version for
verification failures. Transfers time out after 30 minutes. A retry starts
from scratch and clears any interrupted staging file. Only a successful run
clears the warning. Keep the directory exclusive to udl.

Size (up to 512 MiB), SHA-256, SSH exit status, SQLite quick_check and
Navidrome schema checks must pass before publication. Files are private
(0600) and named `navidrome-backup-YYYYMMDDTHHMMSSZ.db` by server creation
time. Only the eight newest such files are retained, including manual retries.
An interrupted transfer or failed verification leaves earlier copies alone.
An error during rotation can leave extra copies. The next success retries
rotation. Legacy `navidrome-server-*.db` files are outside this policy.

## Rehearse recovery

Pick a verified copy, set BACKUP to its absolute path and work in a new private
directory. Use a disposable copy so SQLite cannot change the original.

```sh
scratch=$(mktemp -d) &&
  cp "$BACKUP" "$scratch/navidrome.db" &&
  sqlite3 -init /dev/null -readonly "$scratch/navidrome.db" \
    'PRAGMA integrity_check;
     SELECT count(*), sum(starred), sum(play_count) FROM annotation;
     SELECT count(*) FROM playlist;
     SELECT count(*) FROM playlist_tracks;'
```

Require `ok` and compare the totals with known activity. If they disagree,
try an earlier copy. For an application rehearsal use a matching Navidrome
version in isolation with disposable data and no access to the live service.
Keep scratch private and remove it after the drill. Recover music and server
configuration separately.
