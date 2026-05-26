# evcc Updater

A tiny self-hosted web UI to update [evcc](https://evcc.io) on an embedded
device. It shows the installed version, surfaces the newest release, and lets
you update (or downgrade) with one click. Before each change it **requires a
full backup download**, then **stops the evcc service**, **saves a copy of the
current binary**, swaps in the new one, and **starts evcc again** —
automatically rolling back if anything goes wrong.

It is a single static Go binary with the web UI baked in. No runtime, no
dependencies, no database. Designed to be dropped onto a Raspberry Pi or
similar and run.

![evcc-styled UI](docs/screenshot.png)

## Why Go?

evcc itself is written in Go, so this tool cross-compiles to a single static
binary for ARM/ARM64/amd64 with no runtime to install on the device — exactly
what you want on an embedded board.

## Features

- Reads the installed version via `evcc --version`
- **One-click "update available"** — the installed-version card surfaces the
  newest stable release (`installed → latest`) with a single update button
- Full release list (reinstall / **downgrade** / pre-releases) tucked behind a
  collapsible "Available versions" section
- Release notes rendered as proper markdown (headings, bullets, commit SHAs
  stripped, `#PR` references linked)
- Automatically picks the correct download for the device's architecture and
  verifies it against GitHub's published SHA-256 checksums
- **Mandatory full backup before any change** — download a `.tar.gz` of the
  binary, database and config; the confirm dialog won't proceed without it
- Stops evcc → backs up the binary → installs → starts evcc, shown live on an
  **evcc-style progress bar**, with **automatic rollback** if anything fails
- **Upload your own build** — install a custom evcc binary (or `.tar.gz`); the
  architecture is verified (stdlib ELF parser) before anything is touched
- Plain-language error messages and hints throughout (no jargon)
- Looks like evcc: Montserrat font (embedded), evcc green, light/dark theme

## Build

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
| `--binary` | auto | Path to the evcc binary to replace (auto-detected via `$PATH` and common locations) |
| `--service` | `evcc` | systemd unit name to stop/start |
| `--backup-dir` | `/var/lib/evcc-updater/backups` | Where old binaries are kept |
| `--db` | `/var/lib/evcc/evcc.db` | evcc database, included in downloadable backups |
| `--config` | auto | evcc config yaml (auto-detected: `/etc/evcc.yaml`, `/etc/evcc.yml`, `/etc/evcc/evcc.yaml`) |
| `--arch` | this build's arch | Release asset to download (`linux-amd64`, `linux-arm64`, `linux-armv6`) |
| `--sudo` | on unless root | Prefix `systemctl` with `sudo -n` |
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
  `evcc` binary is copied into `--backup-dir`. Used for the automatic rollback.
- **Downloadable full backup** (to your browser): a `.tar.gz` containing the
  binary, the database (`--db`) and the config (`--config`), plus a
  `manifest.txt` listing each file's original path. Downloading one is
  **mandatory** — the update/reinstall/downgrade/upload confirm dialog stays
  disabled until you've downloaded a backup, and the requirement resets after
  each successful change. Restore by extracting the files back to the paths
  listed in the manifest.

## Security notes

- Bind it to your trusted LAN only. It has no authentication and can replace a
  system binary and restart a service — do not expose it to the internet.
  Put it behind your existing reverse proxy / VPN if you need remote access.
- It only ever extracts the single file named `evcc` from a release/uploaded
  archive, and verifies the SHA-256 checksum of GitHub downloads before
  installing.
- Uploaded binaries are checked against the device's CPU architecture (ELF
  machine type) before they're installed.
- Backups are never deleted automatically; prune `--backup-dir` yourself if
  space is tight.

## How an update runs

0. You download a full backup (required before the confirm dialog will proceed)
1. Resolve the chosen release and the asset matching the device arch
2. Download the `.tar.gz` to a temp file
3. Verify it against `checksums.txt` from the release (mismatch aborts)
4. Extract the `evcc` binary
5. `systemctl stop evcc`
6. Copy the current binary into `--backup-dir`
7. Atomically swap the new binary into place (write-then-rename)
8. `systemctl start evcc`
9. Confirm the new version with `evcc --version`

If step 7 or 8 fails, the saved backup is restored and evcc is started again.
