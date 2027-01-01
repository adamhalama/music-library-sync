#!/usr/bin/env bash
# Read-only. Anything that cannot be read or run is a failure.
set -eu
set -o pipefail

usage() { printf 'Usage: check-legacy-push.sh [--agents-dir DIR] [--navidrome-config FILE]... [--udl BIN]...\n'; }

agents_dir="$HOME/Library/LaunchAgents"
configs=()
udls=()
while [ "$#" -gt 0 ]; do
    case "$1" in
        --help|-h) usage; exit 0 ;;
        --agents-dir|--navidrome-config|--udl)
            [ "$#" -gt 1 ] && [ -n "$2" ] || { usage >&2; exit 1; }
            case "$1" in
                --agents-dir) agents_dir=$2 ;;
                --navidrome-config) configs+=("$2") ;;
                --udl) udls+=("$2") ;;
            esac
            shift 2 ;;
        *) usage >&2; exit 1 ;;
    esac
done

failed=0
report() {
    local name=$1 problems=$2
    if [ -z "$problems" ]; then
        printf 'PASS %s\n' "$name"
    else
        printf 'FAIL %s: %s\n' "$name" "$problems"
        failed=1
    fi
}

problems=
if [ -d "$agents_dir" ]; then
    problems=$(python3 - "$agents_dir" <<'PY'
from pathlib import Path
import plistlib
import re
import sys

found = []
for path in sorted(Path(sys.argv[1]).iterdir()):
    if path.suffix != ".plist":
        continue
    try:
        with path.open("rb") as handle:
            job = plistlib.load(handle)
        command = " ".join([job.get("Program", ""), *job.get("ProgramArguments", [])])
    except Exception:
        found.append(f"cannot read {path.name}")
        continue
    if re.search(r"\bnavidrome\s+push\b", command):
        found.append(f"{path.name} runs navidrome push")
print("; ".join(found))
PY
    ) || problems="cannot inspect $agents_dir"
fi
report 'installed agents' "$problems"

# Check every loaded job. A push job can have any label.
problems=
if jobs=$(launchctl list); then
    while IFS=$'\t' read -r _ _ label; do
        [ -n "$label" ] && [ "$label" != Label ] || continue
        if ! job=$(launchctl list "$label" 2>/dev/null); then
            # Short-lived jobs can end between the two calls.
            if ! jobs=$(launchctl list) || printf '%s\n' "$jobs" | cut -f 3 | grep -Fxq -- "$label"; then
                problems="$problems cannot read $label;"
            fi
        elif printf '%s' "$job" | tr -s '";[:space:]' ' ' | grep -Eq '(^|[ /])navidrome push( |$)'; then
            problems="$problems $label runs navidrome push;"
        fi
    done <<<"$jobs"
else
    problems='launchctl list failed'
fi
report 'loaded jobs' "$problems"

# Print process IDs only. Arguments can contain private paths.
status=0
problems=$(pgrep -f 'navidrome push|rsync.*--delete-delay') || status=$?
case "$status" in
    0) problems="process $(printf '%s' "$problems" | tr '\n' ' ')" ;;
    1) problems= ;;
    *) problems="pgrep exited $status" ;;
esac
report 'running pushes' "$problems"

# True if a file has exactly one plain top-level "key: value" line.
plain() {
    [ "$(grep -c "^$2:" "$1" 2>/dev/null)" = 1 ] &&
        grep -Eq "^$2:[[:space:]]+$3([[:space:]]+#.*)?[[:space:]]*\$" "$1"
}

# Every file must be safe by itself, because the old build merges them. Only
# plain lines count. Any other YAML form fails instead of being interpreted.
if [ "${#configs[@]}" -eq 0 ]; then
    configs=("${XDG_CONFIG_HOME:-$HOME/.config}/udl/navidrome.yaml" udl.navidrome.yaml)
    # A scheduled job may not have this variable, so check the defaults as well.
    [ -z "${UDL_NAVIDROME_CONFIG:-}" ] || configs+=("$UDL_NAVIDROME_CONFIG")
fi
for config in "${configs[@]}"; do
    problems=
    if [ -e "$config" ] || [ -L "$config" ]; then
        if [ ! -f "$config" ] || [ ! -r "$config" ]; then
            problems='cannot read it'
        elif sed 1d "$config" | grep -Eq '^(---|\.\.\.)' ||
            ! { plain "$config" enabled false || { plain "$config" enabled true && plain "$config" mode local; }; }; then
            problems='needs a plain top-level "enabled: false", or "enabled: true" with "mode: local"'
        fi
    fi
    report "config $config" "$problems"
done

[ "${#udls[@]}" -gt 0 ] || udls=(udl)
for udl in "${udls[@]}"; do
    problems=
    if ! help=$("$udl" navidrome --help 2>&1); then
        problems='cannot run navidrome --help'
    elif printf '%s\n' "$help" | grep -Eq '^[[:space:]]+push([[:space:]]|$)'; then
        problems='still offers navidrome push'
    fi
    report "binary $udl" "$problems"
done

printf 'NOTE This cannot see shell aliases, wrapper scripts or other accounts.\n'
exit "$failed"
