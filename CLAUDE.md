# CLAUDE.md — evcc-updater

Guidance for AI coding sessions in this repo.

## What this is

A self-hosted web UI to manage [evcc](https://evcc.io) on an embedded device,
operated by **non-technical end users**. Single static Go binary with the web
UI and fonts embedded; **stdlib only, no external dependencies, no database.**

- `main.go` — the entire backend (HTTP handlers, update/backup/restore logic).
- `web/index.html` — the entire frontend (one file: HTML + CSS + vanilla JS),
  embedded via `//go:embed`. No build step, no framework.
- `web/font/*.woff2` — Montserrat (evcc's font), embedded and served at `/font/`.
- `packaging/` — systemd unit + optional sudoers.

## #1 design principle: build for absolute non-technical users

Assume every user has zero technical knowledge ("IQ 40 relative to this stuff").
Take it literally. Practically:
- Hide anything they don't need; default to the safe/obvious path; bury advanced
  options behind disclosures.
- Every destructive action → plain-language confirm. Updates/reinstalls/
  downgrades/uploads → **mandatory backup download** first (gated confirm).
- Make dangerous states impossible: non-dismissable locked modal during installs,
  automatic rollback, arch validation, atomic binary swap.
- Plain-language messages + a "👉 what to do" hint. Never jargon or stack traces.

## Match evcc's look exactly

The evcc source is checked out at `../evcc` (`/home/thomaskiss/.sources/evcc`).
When adjusting styling, **read the real evcc source** for exact values rather
than guessing — components in `../evcc/assets/js/components/`, tokens in
`../evcc/assets/css/app.css`. This has paid off repeatedly (Montserrat, the
`%s | evcc` title, the bottom tab bar, the energy-flow progress bar, colors,
the always-on scrollbar). Brand green: `#0ba631` light / `#0fde41` dark.

## Build & deploy

```sh
go build -o evcc-updater .                          # local (amd64)
GOOS=linux GOARCH=arm64 go build -o evcc-updater-pi .  # for the Pi
```

Target device: Raspberry Pi at `192.168.100.156` (also `10.99.99.1` fixed IP),
`ssh pi@192.168.100.156` with passwordless sudo. Deploy:

```sh
scp -o BatchMode=yes evcc-updater-pi pi@192.168.100.156:/tmp/evcc-updater-pi
ssh -o BatchMode=yes pi@192.168.100.156 \
  'sudo install -m755 /tmp/evcc-updater-pi /usr/local/bin/evcc-updater && \
   sudo systemctl restart evcc-updater'
```

Runs as systemd service `evcc-updater` (root), UI on `:7071` (evcc uses `:7070`).
Always `go vet ./...` before deploying.

## Architecture notes

- **Operations are detached.** `POST /api/update|upload|restore` validate input,
  then run the work in a goroutine with `context.Background()` (NOT the request
  context) and return immediately. State lives in the in-memory `currentOp`
  (`operation` struct, mutex-guarded). The browser polls `GET /api/operation`
  every 500ms. This means a browser refresh can't abort an install, and the
  locked progress modal resumes after a reload. Only one operation at a time.
- `installNewBinary()` is the shared stop → backup → swap → start → verify →
  rollback flow used by update, upload, and restore.
- Arch checks use stdlib `debug/elf` (no `file` dependency).
- Auto-detection: `resolveBinary`, `resolveDB`, `resolveConfig` probe common
  locations; a missing config/db is fine (skipped in backups).

## Testing without a real device

Run with a fake `systemctl`/`journalctl` on `PATH` and a throwaway `--binary`,
`--backup-dir`, `--sudo=false`. Drive the UI with headless Chrome for
screenshots / DOM dumps:

```sh
google-chrome --headless=new --disable-gpu --no-sandbox \
  --window-size=820,600 --virtual-time-budget=3000 \
  --screenshot=/tmp/shot.png "http://127.0.0.1:PORT/"
```

To force light mode in a screenshot, inject `class="light"` on `<html>` (the
theme keys off `html.dark`/`html.light` + `prefers-color-scheme`).

## Conventions

- User-facing errors are `*userError{Message, Hint}`; API errors return
  `{error, hint}` as JSON (HTTP 200 so the UI always parses cleanly).
- Progress is a stream of `progressEvent{step, msg, level, hint}`; the frontend
  maps steps to a percentage for the evcc-style bar.
- Tabs are hash-routed (`#/update`, `#/system`, …). `[hidden]` is forced with
  `!important` so `display` rules can't override it.
