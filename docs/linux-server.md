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
