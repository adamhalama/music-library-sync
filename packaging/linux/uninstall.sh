#!/usr/bin/env bash
set -euo pipefail

dry_run=false
purge_data=false
for arg in "$@"; do
    case "$arg" in
        --dry-run) dry_run=true ;;
        --purge-data) purge_data=true ;;
        --help)
            printf 'Usage: %s [--dry-run] [--purge-data]\n' "$0"
            printf '  --purge-data  Remove /etc/udl config and credentials, /var/lib/udl state,\n'
            printf '                /srv/udl-scratch downloads, and the udl user and group.\n'
            exit 0
            ;;
        *) printf 'Unknown option %s\n' "$arg" >&2; exit 2 ;;
    esac
done

run() {
    printf '+'
    printf ' %q' "$@"
    printf '\n'
    if ! "$dry_run"; then
        "$@"
    fi
}

if ! "$dry_run" && [[ $EUID != 0 || $(uname -s) != Linux ]]; then
    printf 'Run this uninstaller as root on Linux.\n' >&2
    exit 1
fi

run systemctl stop 'udl-sync@*.service'
if "$dry_run" || [[ -f /etc/systemd/system/udl-sync@.service ]]; then
    run systemctl disable udl-sync@.service
fi
run rm -f -- /etc/systemd/system/udl-sync@.service
run systemctl daemon-reload
run rm -rf -- /opt/udl
if "$purge_data"; then
    printf 'Purging /etc/udl config and credentials, /var/lib/udl state, and /srv/udl-scratch downloads.\n'
    run rm -rf -- /etc/udl /var/lib/udl /srv/udl-scratch
    if "$dry_run" || getent passwd udl >/dev/null; then
        run userdel udl
    fi
    if "$dry_run" || getent group udl >/dev/null; then
        run groupdel udl
    fi
else
    printf 'Kept /etc/udl, /var/lib/udl, /srv/udl-scratch, and the udl account for reuse.\n'
fi
