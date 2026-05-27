# evcc Updater

A tiny self-hosted web UI to manage [evcc](https://evcc.io) on an embedded
device — built to be operated by **non-technical end users**. It shows the
installed version, surfaces the newest release, and lets you update (or
downgrade, reinstall, or install a custom build) with one click. Before any
change it **automatically downloads a full backup**, then **stops the evcc service**,
**saves a copy of the current binary**, swaps in the new one, and **starts evcc
again** — automatically rolling back if anything goes wrong.

It is a single static Go binary with the web UI (and fonts) baked in. No
runtime, no dependencies, no database. Drop it onto a Raspberry Pi and run.

The UI is matched closely to evcc's own look (Montserrat, brand green, bottom
tab bar, light/dark) so it feels familiar.

![evcc Updater — dark and light](docs/screenshot.png)

## Why Go?

evcc itself is written in Go, so this tool cross-compiles to a single static
binary for ARM/ARM64/amd64 with no runtime to install on the device — exactly
what you want on an embedded board.

## Interface

A bottom tab bar (evcc-style) with four tabs; the URL reflects the active tab
(`#/update`, `#/system`, …) so it survives a refresh:

- **Update** — installed version, a one-click "update available" suggestion
  (`installed → latest stable`), and a collapsible full version list for
  reinstall / **downgrade** / pre-releases. Release notes render as markdown.
- **Upload** — install your own evcc binary or `.tar.gz` (architecture checked).
- **Backups** — download a full backup, and list / download / **restore** the
  binary backups saved automatically before each change.
- **System** — device & install info (service file, paths, versions) and a
  **Download all logs** button (the complete journal as a `.zip`).

## Features

- Reads the installed version via `evcc --version`; auto-detects the binary,
  database and config paths (with sane fallbacks).
- One-click update to the newest **stable** release; arch-matched download
  verified against GitHub's published SHA-256 checksums.
- **Automatic full backup before any change** — a `.zip` of the binary,
  database and config downloads the moment you confirm (no extra step). The
  archive is a zip so it opens natively on Android/Windows/macOS.
- **Refresh-proof, non-dismissable progress modal.** Installs run as a detached
  server-side job, so a page refresh/close can't abort them; the browser polls
  and the locked modal resumes at the right progress after a reload, unlocking
  only when the job truly finishes.
- **Automatic rollback** to the saved backup if the install or restart fails.
- Custom binary / `.tar.gz` upload with ELF architecture validation.
- Restore any previously saved version in one tap.
- Download the **complete** evcc journal (not just the current session).
- Plain-language messages and "what to do" hints throughout — no jargon.
- Looks like evcc: embedded Montserrat font, evcc green, light/dark theme,
  responsive bottom nav (icon-over-label on mobile, beside it at ≥768px).

## Install (prebuilt binary)

Each version tag is built by CI and published as a GitHub Release, so you can
grab a binary for your device with `curl` — no clone, no toolchain:

```sh
# pick your device's arch: linux-arm64 (Pi 3/4/5 64-bit) | linux-armv6 (Pi Zero/1/2) | linux-amd64
ARCH=linux-arm64
curl -fsSL "https://github.com/thokis/evcc-updater/releases/latest/download/evcc-updater_${ARCH}" -o evcc-updater
chmod +x evcc-updater
sudo install -m755 evcc-updater /usr/local/bin/evcc-updater

# first-time service install:
curl -fsSL https://raw.githubusercontent.com/thokis/evcc-updater/main/packaging/evcc-updater.service \
  | sudo tee /etc/systemd/system/evcc-updater.service >/dev/null
sudo systemctl daemon-reload && sudo systemctl enable --now evcc-updater
```

Then open `http://<device-ip>:7071`. Verify checksums against `checksums.txt`
on the release if you like.

## Build

(Only needed for development — end users should use the prebuilt binary above.)

Native:

```sh
go build -o evcc-updater .
```

Cross-compile for a typical embedded target:

```sh
# Raspberry Pi 3/4/5, 64-bit OS
GOOS=linux GOARCH=arm64 go build -o evcc-updater-arm64 .

# Older 32-bit Pi (Zero / 1 / 2)
GOOS=linux GOARCH=arm GOARM=6 go build -o evcc-updater-armv6 .
```

Copy the matching binary to the device.

### Deploy script

`deploy.sh` builds for the device and pushes it over SSH in one step:

```sh
./deploy.sh                      # build arm64, push to the default host, restart
HOST=pi@10.99.99.1 ./deploy.sh   # different host (e.g. the provisioning IP)
ARCH=arm GOARM=6 ./deploy.sh     # 32-bit Pi (Zero/1/2)
./deploy.sh --setup              # first-time: also install + enable the systemd unit
```

It `go vet`s, cross-compiles, scps the binary, installs it to
`/usr/local/bin/evcc-updater`, restarts the service, and prints a health check.
Override `HOST`, `ARCH`, `GOARM`, `SERVICE`, `PORT` via env vars.

## Run

```sh
./evcc-updater                 # listens on :7071, auto-detects everything
```

Then open `http://<device-ip>:7071`. (evcc's own web UI is on `:7070`, so the
updater uses `:7071` to avoid a clash.)

### Options

| Flag | Default | Purpose |
|------|---------|---------|
| `--listen` | `:7071` | Address/port for the web UI (evcc uses `:7070`) |
| `--binary` | auto | evcc binary to replace (auto: `$PATH`, common locations, else `/usr/bin/evcc`) |
| `--service` | `evcc` | systemd unit name to stop/start |
| `--backup-dir` | `/var/lib/evcc-updater/backups` | Where old binaries are kept |
| `--db` | auto | evcc database (auto: `/var/lib/evcc/evcc.db`, then `~/.evcc/evcc.db`) |
| `--config` | auto | evcc config yaml (auto: `/etc/evcc.yaml`, `/home/evcc/evcc.yaml`, …) |
| `--arch` | this build's arch | Release asset to download (`linux-amd64`, `linux-arm64`, `linux-armv6`) |
| `--sudo` | on unless root | Prefix `systemctl`/`journalctl` with `sudo -n` |
| `--repo` | `evcc-io/evcc` | GitHub repo to pull releases from |

## Permissions (important)

On a normal install the evcc binary lives in a root-owned directory like
`/usr/bin` or `/usr/local/bin`, which the unprivileged `evcc` user **cannot
write to**. Replacing the binary and running `systemctl stop/start evcc` both
require administrator rights. There are two ways to handle this:

**A) Run the updater as root (simplest, recommended for a dedicated device)**

Use the provided service unit (runs as `root`):

```sh
sudo cp evcc-updater /usr/local/bin/
sudo cp packaging/evcc-updater.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now evcc-updater
```

**B) Run as the unprivileged `evcc` user**

This only works if the evcc binary lives somewhere the `evcc` user can write
(e.g. `/opt/evcc/evcc` owned by `evcc`) — it will **not** work for a binary in
`/usr/bin`. Grant just the two systemctl actions via sudoers and run the
updater with `--sudo`:

```sh
sudo cp packaging/evcc-updater.sudoers /etc/sudoers.d/evcc-updater
sudo chmod 0440 /etc/sudoers.d/evcc-updater
```

Then in the service unit set `User=evcc`, add `--sudo --binary /opt/evcc/evcc`
to `ExecStart`, and point `--binary` at the writable location. The
`StateDirectory=evcc-updater` line already gives the `evcc` user a writable
`/var/lib/evcc-updater` for backups.

## Backups

There are two distinct backups:

- **Automatic binary backup** (server-side): before each install the current
  `evcc` binary is copied into `--backup-dir`. Powers the automatic rollback
  and the **Restore** list on the Backups tab.
- **Downloadable full backup** (to your browser): a `.zip` containing the
  binary, the database (`--db`) and the config (`--config`), plus a
  `manifest.txt` listing each file's original path. It downloads
  **automatically** the moment you confirm an update/reinstall/downgrade/upload,
  so a restore point always exists before a change. (You can also grab one any
  time from the Backups tab.) Restore by extracting the files back to the paths
  listed in the manifest. Files that don't exist are simply skipped (a missing
  config is fine).

## How an update runs

0. A full backup `.zip` downloads automatically the moment you confirm.
1. The browser POSTs to start the job and the server runs it **detached** (so a
   refresh can't abort it); the browser follows progress by polling
   `/api/operation` and shows a locked, non-dismissable modal.
2. Resolve the chosen release and the asset matching the device arch.
3. Download the `.tar.gz`, verify it against the release `checksums.txt`.
4. Extract the `evcc` binary.
5. `systemctl stop evcc`.
6. Copy the current binary into `--backup-dir`.
7. Atomically swap the new binary into place (write-then-rename).
8. `systemctl start evcc`.
9. Confirm the new version with `evcc --version`.

If step 7 or 8 fails, the saved backup is restored and evcc is started again.
Custom-binary uploads and restores follow the same stop → backup → swap →
start → verify → rollback flow.

## HTTP endpoints

| Method & path | Purpose |
|---------------|---------|
| `GET /` | Web UI |
| `GET /api/status` | Installed version + resolved paths |
| `GET /api/releases` | Recent GitHub releases (arch-matched, with notes) |
| `POST /api/update` `{tag}` | Start an update (detached) |
| `POST /api/upload` (multipart `file`) | Start a custom-binary install (detached) |
| `POST /api/restore` `{name}` | Restore a saved backup (detached) |
| `GET /api/operation` | Current/last operation status + progress events (polled) |
| `GET /api/backup` | Download a full backup (`.zip`) |
| `GET /api/backups` | List saved binary backups |
| `GET /api/backups/get?name=` | Download one saved backup |
| `GET /api/system` | Device / install / service info |
| `GET /api/logs/download` | Complete evcc journal as a `.zip` |

## Security notes

- Bind it to your trusted LAN only. It has no authentication and can replace a
  system binary and restart a service — do not expose it to the internet.
  Put it behind your existing reverse proxy / VPN if you need remote access.
- It only ever extracts the single file named `evcc` from a release/uploaded
  archive, and verifies the SHA-256 checksum of GitHub downloads before
  installing.
- Uploaded (and restored) binaries are checked against the device's CPU
  architecture (ELF machine type) before they're installed.
- Operation state lives in memory: it survives a browser refresh, but not the
  updater process restarting (which doesn't happen during an evcc update).
- Old binary backups are pruned automatically to the newest `--keep-backups`
  (default 5); set it to `0` to keep all.

## License & credits

evcc-updater is licensed under the [MIT License](LICENSE) — the **same license
as evcc**, so there is no licensing conflict.

This is an **unofficial** companion tool. It is **not affiliated with, nor
endorsed by, the evcc project**. "evcc" and the evcc logo belong to the evcc
project (evcc.io).

Bundled third-party assets:

- **evcc** — © evcc.io, [MIT](https://github.com/evcc-io/evcc/blob/master/LICENSE).
  The UI deliberately mirrors evcc's look, and the app icon is derived from
  evcc's lightning mark (with an added "update" badge).
- **Montserrat** font — © The Montserrat Project Authors, licensed under the
  [SIL Open Font License 1.1](web/font/OFL.txt).
