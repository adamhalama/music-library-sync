# Adapter Dependency Matrix (`scdl` / `yt-dlp`)

`udl` currently uses a strict external dependency contract for SoundCloud adapters.

## Scope

- Enforced tools:
  - `scdl` for `adapter.kind: scdl`
  - `yt-dlp` for SoundCloud preflight/enumeration (`adapter.kind: scdl` and `adapter.kind: scdl-freedl`)
  - managed Python runtime with `pyrekordbox` for Rekordbox playlist sync
- Enforcement point: `udl doctor`
- Transitional tool: `spotdl` remains supported but is outside strict matrix enforcement in this phase.

## Supported matrix

| Tool | Supported range | Notes |
|---|---|---|
| `scdl` | `>= 3.0.0` and `< 4.0.0` | Required only for `adapter.kind: scdl`; must support `--yt-dlp-args` passthrough. |
| `yt-dlp` | `>= 2024.1.0` and `< 2027.0.0` | Used for SoundCloud preflight/enumeration. `scdl-freedl` media download execution is browser handoff for HypeEdit links. |
| `python@3.12` | Homebrew dependency | Used to create UDL's private Rekordbox Python venv. Tarball users may provide any `python3 >= 3.8`. |
| `pyrekordbox` | `0.4.4` | Installed into UDL's private venv on first Rekordbox sync use. |

Known-bad versions can be blocked explicitly in doctor matrix rules as regressions are discovered.

## Upgrade behavior

1. Upgrade external tools (`brew upgrade scdl yt-dlp`, pip, or distro tooling).
2. Run `udl doctor` and verify matrix compatibility before running `udl sync`.
3. If doctor reports out-of-range or blocked version, either:
   - downgrade to a supported version, or
   - update `udl` when matrix support is expanded in a release.

## Rollback behavior

1. Reinstall supported tool versions.
2. Re-run `udl doctor` to confirm compatibility.
3. Resume `udl sync`.

## Homebrew behavior

- Homebrew formula installs `udl` and depends on external formulas for:
  - `python@3.12`
  - `scdl`
  - `yt-dlp`
- Rekordbox Python packages are not installed globally by Homebrew. UDL creates a private venv under `defaults.state_dir/rekordbox/python-venv` and repairs it with `udl rekordbox deps ensure`.
- `spotdl` is not required as a Homebrew formula dependency in this phase.

## Release direction

The public macOS release path now uses the external dependency contract by default:

- Homebrew installs `udl` with external `scdl` and `yt-dlp` formula dependencies
- Tarball installs ship `udl` only and rely on `doctor` / TUI repair guidance when tools are missing

## Linux server

The [server installer](linux-server.md) pins scdl 3.0.9, yt-dlp 2026.11.23, a static FFmpeg and ffprobe build from the 8.1.4 series, and deemix CLI 0.1.0. The deemix release embeds Node 20.
