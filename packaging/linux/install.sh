#!/usr/bin/env bash
set -euo pipefail
umask 022

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
dry_run=false
if [[ ${1:-} == --dry-run ]]; then
    dry_run=true
    shift
fi
if [[ ${1:-} == --help || $# -gt 1 ]]; then
    printf 'Usage: %s [--dry-run] [path/to/linux-amd64/udl]\n' "$0"
    exit "$(( $# > 1 ))"
fi
binary=${1:-"$script_dir/../../dist/linux-amd64/udl"}

run() {
    printf '+'
    printf ' %q' "$@"
    printf '\n'
    if ! "$dry_run"; then
        "$@"
    fi
}

if ! "$dry_run"; then
    if [[ $EUID != 0 || $(uname -s) != Linux || $(uname -m) != x86_64 ]]; then
        printf 'Run this installer as root on x86_64 Linux.\n' >&2
        exit 1
    fi
    if [[ ! -x $binary ]]; then
        printf 'Linux udl binary missing or not executable at %s. Run make build-linux-amd64.\n' "$binary" >&2
        exit 1
    fi
    python3 -m ensurepip --version >/dev/null || {
        printf 'Python venv support is required. Install python3-venv on Ubuntu.\n' >&2
        exit 1
    }
fi

ffmpeg_release=autobuild-2026-12-06-12-40
ffmpeg_archive=ffmpeg-n8.1.4-4-g49be4137df-linux64-gpl-8.1.tar.xz
ffmpeg_sha=8b309a5a7024eb1b5e34d2fed70a329f5194b50cdfbcd5b26ddff9f879a78089
deemix_sha=444bad5d2a93fde7c17f59353d2afba1dc8fac6a711fa5de308ac833ed3dc5b3
work_dir=/tmp/udl-install.XXXXXX
if ! "$dry_run"; then
    work_dir=$(mktemp -d "$work_dir")
    trap 'rm -rf -- "$work_dir"' EXIT
fi
run curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    "https://github.com/BtbN/FFmpeg-Builds/releases/download/$ffmpeg_release/$ffmpeg_archive" \
    -o "$work_dir/$ffmpeg_archive"
run curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    'https://github.com/bambanah/deemix/releases/download/deemix-cli%400.1.0/deemix-cli-linux-x64' \
    -o "$work_dir/deemix"
printf '%s  %s\n%s  %s\n' "$ffmpeg_sha" "$work_dir/$ffmpeg_archive" "$deemix_sha" "$work_dir/deemix" | run sha256sum --check
run tar -xJf "$work_dir/$ffmpeg_archive" -C "$work_dir" --strip-components=2 \
    --wildcards '*/bin/ffmpeg' '*/bin/ffprobe'

if "$dry_run" || ! getent passwd udl >/dev/null; then
    run useradd --system --user-group --home-dir /var/lib/udl --shell /usr/sbin/nologin udl
fi
run install -d -m 0755 /opt/udl /opt/udl/bin
if [[ -L /opt/udl/venv || ( -e /opt/udl/venv && ! -O /opt/udl/venv ) ]]; then
    run rm -rf -- /opt/udl/venv
fi
run install -d -o root -g root -m 0755 /opt/udl/venv
run install -d -o udl -g udl -m 0700 /var/lib/udl /srv/udl-scratch
run install -d -o udl -g udl -m 0700 /srv/udl-scratch/soundcloud-public /srv/udl-scratch/spotify-deemix
run python3 -m venv /opt/udl/venv
run /opt/udl/venv/bin/python -m pip \
    --disable-pip-version-check --no-cache-dir install scdl==3.0.9 yt-dlp==2026.11.23
run install -m 0755 -- "$binary" /opt/udl/bin/udl
run install -m 0755 "$work_dir/deemix" "$work_dir/ffmpeg" "$work_dir/ffprobe" /opt/udl/bin/

run install -d -o root -g udl -m 0750 /etc/udl
run install -d -o root -g root -m 0700 /etc/udl/credentials
if "$dry_run" || [[ ! -e /etc/udl/config.yaml ]]; then
    run install -o root -g udl -m 0640 "$script_dir/config.example.yaml" /etc/udl/config.yaml
fi
for name in soundcloud-client-id deezer-arl spotify-client-id spotify-client-secret; do
    credential=/etc/udl/credentials/$name
    if "$dry_run" || [[ ! -e $credential ]]; then
        run install -o root -g root -m 0600 /dev/null "$credential"
    fi
done
run install -m 0644 "$script_dir/udl-sync@.service" /etc/systemd/system/udl-sync@.service
run systemctl daemon-reload
printf 'Configure source URLs and fill the credential files before starting an instance.\n'
