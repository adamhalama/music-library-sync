# Run udl on a Linux server

The package targets Ubuntu 24.04 x86_64. It installs a static udl binary, scdl 3.0.9 and yt-dlp 2026.11.23 in a root-owned virtual environment, and FFmpeg and ffprobe from a checksum-pinned BtbN 8.1.4 build. The bambanah deemix CLI 0.1.0 release bundles Node 20. Start the service instances manually.

## Install

Run `make build-linux-amd64`, then copy `dist/linux-amd64/udl` and `packaging/linux/` to the server. Run these commands from the directory containing both paths.

```sh
packaging/linux/install.sh --dry-run dist/linux-amd64/udl
sudo packaging/linux/install.sh dist/linux-amd64/udl
```

The installer uses `python3-venv`, curl, tar, xz, and sha256sum. If Python venv support is missing on Ubuntu, install it with `sudo apt-get install python3-venv`. The included FFmpeg build needs no distro FFmpeg package. Rerunning the installer preserves your config and credential contents. It creates the example target directories `/srv/udl-scratch/soundcloud-public` and `/srv/udl-scratch/spotify-deemix` as `udl`-owned mode `0700`. If you change `target_dir`, create the replacement directory first with the same owner and mode. Stop running instances before changing adapters.

Edit `/etc/udl/config.yaml` to choose SoundCloud and Spotify URLs you want to test. The example uses separate subdirectories of `/srv/udl-scratch` and enables append-only mode for SoundCloud.

## Add credentials

The installer creates empty root-owned files with mode 0600. Use `sudoedit` and put one value on a single line in each file.

```sh
sudoedit /etc/udl/credentials/soundcloud-client-id
sudoedit /etc/udl/credentials/deezer-arl
sudoedit /etc/udl/credentials/spotify-client-id
sudoedit /etc/udl/credentials/spotify-client-secret
```

SoundCloud uses the SoundCloud client ID. Spotify with deemix requires the Deezer ARL and both Spotify app credential values. udl resolves those app credentials before playlist enumeration. systemd supplies credentials through `LoadCredential=`, and udl reads them from the service credential directory.

## Check readiness

Run doctor under the service account with the same tool path and credential files. It checks dependency versions, the presence of credentials, and write access to the configured target and state directories.

```sh
sudo systemd-run --wait --pipe --collect \
  -p User=udl -p Group=udl -p ProtectSystem=strict -p ProtectHome=yes -p PrivateTmp=yes \
  -p 'ReadWritePaths=/var/lib/udl /srv/udl-scratch' \
  --setenv=HOME=/var/lib/udl \
  --setenv=PATH=/opt/udl/bin:/opt/udl/venv/bin:/usr/local/bin:/usr/bin:/bin \
  -p LoadCredential=soundcloud-client-id:/etc/udl/credentials/soundcloud-client-id \
  -p LoadCredential=deezer-arl:/etc/udl/credentials/deezer-arl \
  -p LoadCredential=spotify-client-id:/etc/udl/credentials/spotify-client-id \
  -p LoadCredential=spotify-client-secret:/etc/udl/credentials/spotify-client-secret \
  /opt/udl/bin/udl --config /etc/udl/config.yaml doctor
```

## Start a source

```sh
sudo systemctl start udl-sync@soundcloud-public
sudo journalctl -u udl-sync@soundcloud-public -e
sudo systemctl start udl-sync@spotify-deemix
sudo journalctl -u udl-sync@spotify-deemix -e
```

Systemd runs one job per instance. udl also holds a nonblocking lock on the canonical state-file path, which coordinates with direct CLI runs. The service uses `/var/lib/udl` as its home directory. scdl uses temporary XDG config and cache directories for each process. udl's direct yt-dlp metadata and duration probes disable yt-dlp's cache, so managed SoundCloud credentials and client IDs do not enter the shared service cache.

If the log says `needs attention: Deezer ARL invalid or expired`, replace `/etc/udl/credentials/deezer-arl` with `sudoedit`, then start the source again. The failed run leaves Spotify state untouched and keeps any files published before the rejection. Doctor checks whether an ARL is present.

## Remove

```sh
packaging/linux/uninstall.sh --dry-run
sudo packaging/linux/uninstall.sh
```

This stops the instances and removes the unit and tools. It keeps the service account, config, credentials, state, and scratch data for reuse. Pass `--purge-data` to delete `/etc/udl` credentials and config, `/var/lib/udl` state, `/srv/udl-scratch` downloads, and the `udl` account.

## Publish one Spotify playlist

Ordinary `sync` jobs still write only to scratch. For manual publication, use a separate config with exactly one enabled Spotify playlist and its ID in `library_sync.publish_source`. Pre-create three separate directories for scratch, state and music. Use literal absolute paths without symlinks. Keep scratch and state private to the service account. Give Navidrome read-only access to the music root. Use a dedicated Navidrome library with OpenSubsonic ISRC support and a user allowed to scan and stream.

```yaml
version: 1
defaults:
  state_dir: /srv/demo/state
sources:
  - id: spotify-demo
    enabled: true
    type: spotify
    url: https://open.spotify.com/playlist/0123456789ABCDEFGHIJK9
    target_dir: /srv/demo/scratch
    state_file: demo.spotify
    adapter: {kind: deemix}
library_sync:
  publish_source: spotify-demo
  root: /srv/demo/music
  navidrome:
    url: http://127.0.0.1:4533
    username: demo
    password_file: /srv/demo/private/navidrome-password
    scan_lock: /srv/demo/state/scan.lock
```

Replace the example URL with a public Spotify playlist. Supply the same Spotify and deemix credentials as for scratch and a mode-0600 Navidrome password file or `UDL_NAVIDROME_PASSWORD`. Use a trusted working directory, binary path and config. Pass only the enabled ID from the caller. The existing systemd job has no library write access and stays unchanged.

```sh
udl --config /srv/demo/config.yaml library publish spotify-demo
```

The command holds the downloader's source lock, reads the complete playlist, and downloads missing IDs through deemix. It accepts a single MP3 or FLAC with the expected ISRC and duration and checks that the audio decodes. For MP3, the packet count must match a frame count declared in a Xing, Info or VBRI header. Files without a declared count fail verification even if their duration matches Spotify. Existing scratch files require exact paths in Spotify v2 state. No filename matching or removal runs. The private file beside state (`demo.spotify.verified.json`) records source and playlist IDs, ordered membership including duplicates, and each verified relative path, ISRC, size and SHA-256. Publication installs exact bytes at `music/spotify-demo/<relative path>` without replacing anything. A retry checks the files again and requests a fresh scan, including when nothing new was copied.

Exit 0 means stdout holds one private JSON result. Read each row even on exit 0. A nonzero exit means no usable result, for example when another sync has the lock or the playlist could not be read in full.

- `sourceId` identifies the configured source. Each entry in `tracks` has `spotifyId`, one-based `position`, `title`, `artist`, `outcome`, `publication` and `playback`. Titles and artists may be empty. Repeated positions for one ID share a single outcome. Count additions by distinct ID.
- `new` and `present` mean published or already byte-identical. `skipped` means no matching Deezer recording. `failed` means a download, verification or publication failed. Keep the SHA-256 of published tracks private.
- A published track can still be `pending` while indexing catches up or `unavailable` after a scan error, ambiguous lookup or failed stream check. Offer Play only for `available` with an `audioId`. This requires one matching ISRC across the catalog and a full raw stream matching the verified digest. The scan and playback checks have a shared two-minute limit.

To stop publication, remove `publish_source` and stop invoking `library publish`. Keep the audio, state and verified records. Scratch jobs remain independent. No Mac, peer, Syncthing or scheduled scan is required.
