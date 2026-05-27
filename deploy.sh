#!/usr/bin/env bash
#
# Build evcc-updater for the device and deploy it over SSH.
#
#   ./deploy.sh                     # build arm64, push to the default host, restart
#   HOST=pi@10.99.99.1 ./deploy.sh  # different host (e.g. the provisioning IP)
#   ARCH=arm GOARM=6 ./deploy.sh    # 32-bit Pi (Zero/1/2)
#   ./deploy.sh --setup             # first-time: also install + enable the systemd unit
#
set -euo pipefail
cd "$(dirname "$0")"

HOST="${HOST:-pi@192.168.100.156}"   # ssh target
ARCH="${ARCH:-arm64}"                # GOARCH (arm64 | arm | amd64)
GOARM="${GOARM:-}"                   # set to 6 for 32-bit ARM
SERVICE="${SERVICE:-evcc-updater}"   # systemd unit name
PORT="${PORT:-7071}"                 # web UI port (for the health check)
REMOTE_BIN="/usr/local/bin/evcc-updater"
SSH=(ssh -o ConnectTimeout=10 -o BatchMode=yes "$HOST")
SCP=(scp -o ConnectTimeout=10 -o BatchMode=yes)
out="evcc-updater-${ARCH}${GOARM}"

echo "▶ building (GOARCH=$ARCH${GOARM:+ GOARM=$GOARM}) …"
go vet ./...
GOOS=linux GOARCH="$ARCH" ${GOARM:+GOARM="$GOARM"} go build -o "$out" .

echo "▶ copying to $HOST …"
"${SCP[@]}" "$out" "$HOST:/tmp/evcc-updater.new"

if [[ "${1:-}" == "--setup" ]]; then
  echo "▶ first-time setup (installing systemd unit) …"
  "${SCP[@]}" packaging/evcc-updater.service "$HOST:/tmp/evcc-updater.service"
  "${SSH[@]}" "
    sudo install -m755 /tmp/evcc-updater.new $REMOTE_BIN &&
    sudo cp /tmp/evcc-updater.service /etc/systemd/system/ &&
    sudo systemctl daemon-reload &&
    sudo systemctl enable --now $SERVICE &&
    rm -f /tmp/evcc-updater.new /tmp/evcc-updater.service"
else
  echo "▶ installing + restarting on $HOST …"
  "${SSH[@]}" "
    sudo install -m755 /tmp/evcc-updater.new $REMOTE_BIN &&
    sudo systemctl restart $SERVICE &&
    rm -f /tmp/evcc-updater.new"
fi

echo "▶ verifying …"
echo "  service: $("${SSH[@]}" "systemctl is-active $SERVICE" || true)"
"${SSH[@]}" "curl -s -o /dev/null -w '  web:     HTTP %{http_code}\n' http://localhost:$PORT/api/status" || true
echo "✓ deployed"
