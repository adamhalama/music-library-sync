#!/usr/bin/env bash
set -euo pipefail

repo=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -p "$work/library/real/Nested" "$work/outside" "$work/home"
ln -s real "$work/library/alias"
ln -s "$work/outside" "$work/library/escape"
cat >"$work/syncthing" <<'SH'
#!/usr/bin/env bash
if [ "$*" != 'cli config folders udl-music dump-json' ]; then
    exit 2
fi
jq -n --arg path "$FIXTURE_ROOT" '{
    id: "udl-music", path: $path, type: "sendreceive", ignoreDelete: true,
    ignorePerms: true, fsWatcherEnabled: true, fsWatcherDelayS: 2,
    versioning: {type: "staggered", params: {maxAge: "2592000"},
                 fsPath: ".stversions", fsType: "basic"}
}'
SH
chmod +x "$work/syncthing"
export FIXTURE_ROOT="$work/library"
configure() {
    env -u XDG_STATE_HOME HOME="$work/home" SYNCTHING_BIN="$work/syncthing" \
        "$repo/deploy/syncthing/configure-folder.sh" --dry-run --root "$FIXTURE_ROOT" \
        --peer-device AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA --append-only "$1"
}
check() {
    env -u STGUIADDRESS -u STGUIAPIKEY HOME="$work/home" SYNCTHING_BIN="$work/syncthing" \
        "$repo/deploy/syncthing/check-folder.sh" --append-only "$1"
}
configure real/Nested >/dev/null
{
    cat "$repo/deploy/syncthing/stignore.template"
    printf '/real/Nested\n'
} >"$FIXTURE_ROOT/.stignore"
check real/Nested >/dev/null
for folder in alias alias/Nested escape; do
    for command in configure check; do
        if "$command" "$folder" >"$work/output" 2>&1 ||
            ! grep -Fq 'must be a resolved path under the library root' "$work/output"; then
            cat "$work/output" >&2
            printf 'Expected %s to reject append-only path %s\n' "$command" "$folder" >&2
            exit 1
        fi
    done
done
for folder in Real/Nested real/nested; do
    {
        cat "$repo/deploy/syncthing/stignore.template"
        printf '/%s\n' "$folder"
    } >"$FIXTURE_ROOT/.stignore"
    for command in configure check; do
        if "$command" "$folder" >"$work/output" 2>&1 ||
            ! grep -Fq 'must use the exact spelling on disk' "$work/output"; then
            cat "$work/output" >&2
            printf 'Expected %s to reject append-only spelling %s\n' "$command" "$folder" >&2
            exit 1
        fi
    done
done
printf 'PASS configure and check reject append-only symlink aliases and mismatched spelling\n'
