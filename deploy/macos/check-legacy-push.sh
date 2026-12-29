#!/usr/bin/env bash
set -eu
set -o pipefail

usage() { printf 'Usage: check-legacy-push.sh [--agents-dir DIR] [--navidrome-config FILE]... [--udl BIN]...\n'; }
die() { printf 'Error: %s\n' "$*" >&2; exit 1; }

agents_dir="$HOME/Library/LaunchAgents"
configs=(); has_configs=false
udls=(); has_udls=false
while [ "$#" -gt 0 ]; do
    case "$1" in
        --agents-dir|--navidrome-config|--udl)
            [ "$#" -gt 1 ] && [ -n "$2" ] && [[ $2 != --* ]] || die "$1 requires a value"
            case "$1" in
                --agents-dir) agents_dir=$2 ;;
                --navidrome-config) configs+=("$2"); has_configs=true ;;
                --udl) udls+=("$2"); has_udls=true ;;
            esac
            shift 2 ;;
        --help|-h) usage; exit 0 ;;
        *) usage >&2; die "unknown argument $1" ;;
    esac
done

failed=0
pass() { printf 'PASS %s\n' "$*"; }
fail() { printf 'FAIL %s\n' "$*"; failed=1; }

if [ ! -d "$agents_dir" ]; then
    pass "installed agents (no directory at $agents_dir)"
elif agent_out=$(python3 - "$agents_dir" 2>&1 <<'PY'
import os, plistlib, re, sys
bad, pat = False, re.compile(r"\bnavidrome\s+push\b")
try:
    names = sorted(n for n in os.listdir(sys.argv[1]) if n.endswith(".plist"))
except OSError as exc:
    sys.exit(f"unreadable directory {sys.argv[1]}: {exc}")
for name in names:
    path = os.path.join(sys.argv[1], name)
    try:
        with open(path, "rb") as fh:
            data = plistlib.load(fh)
    except Exception as exc:
        print(f"unreadable plist {path}: {exc}"); bad = True; continue
    if not isinstance(data, dict):
        continue
    parts = ([data["Program"]] if isinstance(data.get("Program"), str) else []) + (
        [x for x in data["ProgramArguments"] if isinstance(x, str)] if isinstance(data.get("ProgramArguments"), list) else []
    )
    if pat.search(" ".join(parts)):
        print(f"runs navidrome push: {name}"); bad = True
sys.exit(1 if bad else 0)
PY
); then
    pass "installed agents in $agents_dir"
else
    while IFS= read -r line; do [ -n "$line" ] && fail "installed agent: $line"; done <<<"$agent_out"
fi

if ! list_out=$(launchctl list 2>&1); then
    fail "loaded launchd jobs (launchctl list failed)"
else
    uid=$(id -u); job_bad=0
    labels=$(printf '%s\n' "$list_out" | awk 'NR > 1 && tolower($3) ~ /udl|navidrome/ { print $3 }')
    if [ -n "$labels" ]; then
        while IFS= read -r label; do
            [ -n "$label" ] || continue
            if ! job_out=$(launchctl print "gui/$uid/$label" 2>&1); then
                fail "loaded launchd job unreadable: $label"; job_bad=1
            elif printf '%s' "$job_out" | tr '\n\r\t' '   ' | tr -s ' ' | grep -Eq '(^|[^A-Za-z0-9_])navidrome push([^A-Za-z0-9_]|$)'; then
                fail "loaded launchd job runs navidrome push: $label"; job_bad=1
            fi
        done <<<"$labels"
    fi
    [ "$job_bad" -eq 0 ] && pass "loaded launchd jobs"
fi

rc=0
ps_out=$(pgrep -fl 'navidrome push|rsync.*--delete-delay' 2>/dev/null) || rc=$?
if [ "$rc" -eq 1 ]; then
    pass "running processes"
elif [ "$rc" -eq 0 ]; then
    fail "running process: $(printf '%s' "$ps_out" | tr '\n' '; ' | sed 's/; $//')"
else
    fail "running processes (pgrep exited $rc)"
fi

if ! "$has_configs"; then
    [ -n "${UDL_NAVIDROME_CONFIG:-}" ] && configs+=("$UDL_NAVIDROME_CONFIG")
    configs+=("${XDG_CONFIG_HOME:-$HOME/.config}/udl/navidrome.yaml" "$PWD/udl.navidrome.yaml")
fi
cfg_bad=0
for cfg in ${configs[@]+"${configs[@]}"}; do
    [ -e "$cfg" ] || [ -L "$cfg" ] || continue
    if [ ! -f "$cfg" ] || [ ! -r "$cfg" ]; then
        fail "navidrome config unreadable: $cfg"; cfg_bad=1
    elif grep -Fq 'enabled' "$cfg"; then
        count=$(grep -Ec '^enabled:' "$cfg" || true)
        if [ "$count" -ne 1 ] || ! grep -Eq '^enabled:[[:space:]]*false[[:space:]]*(#.*)?$' "$cfg"; then
            fail "navidrome config ($cfg): set enabled: false"; cfg_bad=1
        fi
    fi
done
[ "$cfg_bad" -eq 0 ] && pass "navidrome config files"

"$has_udls" || udls=(udl)
for bin in ${udls[@]+"${udls[@]}"}; do
    if ! help_out=$("$bin" navidrome --help 2>&1); then
        fail "udl binary cannot run navidrome --help: $bin"
    elif printf '%s\n' "$help_out" | grep -Eq '^[[:space:]]+push([[:space:]]|$)'; then
        fail "udl binary still offers navidrome push: $bin"
    else
        pass "udl binary: $bin"
    fi
done

printf 'NOTE Cannot see shell aliases, wrapper scripts, other accounts, or loaded jobs without udl or navidrome in their label.\n'
exit "$failed"
