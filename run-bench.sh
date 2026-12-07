#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

RUNTIME="${1:?Usage: ./run-bench.sh <node|bun> <seyfert|discord_js|oceanic_js|eris|detritus-client> [shards=288] [spw=8] [trace=./traces/latest] [duration-sec=840] [speed=1.0] [wave-size=2] [wave-interval-ms=5000]}"
LIB="${2:?Missing library name}"
SHARDS="${3:-288}"
SPW="${4:-8}"
TRACE="${5:-${SCRIPT_DIR}/traces/latest}"
DURATION="${6:-840}"
SPEED="${7:-1.0}"
WAVE_SIZE="${8:-2}"
WAVE_INTERVAL_MS="${9:-5000}"

CERTS_DIR="${CERTS_DIR:-${SCRIPT_DIR}/certs}"
HARNESS_BIN="${HARNESS_BIN:-discord-bench}"
REPLAYER_CORES="${REPLAYER_CORES:-0-3}"
CLIENT_CORES="${CLIENT_CORES:-4-15}"

if ! command -v "$HARNESS_BIN" >/dev/null 2>&1; then
  if [[ -x "${SCRIPT_DIR}/harness/discord-bench" ]]; then
    HARNESS_BIN="${SCRIPT_DIR}/harness/discord-bench"
  else
    echo "error: discord-bench binary not found; build it with: (cd harness && go build -o discord-bench ./cmd/discord-bench)" >&2
    exit 1
  fi
fi

if [[ ! -f "${CERTS_DIR}/server.crt" || ! -f "${CERTS_DIR}/server.key" || ! -f "${CERTS_DIR}/ca.crt" ]]; then
  "$HARNESS_BIN" gen-cert --out "$CERTS_DIR"
fi

HOSTS_BACKUP="/tmp/hosts.discord-bench.bak.$$"
cp /etc/hosts "$HOSTS_BACKUP"

REPLAYER_PID=""
cleanup() {
  if [[ -n "$REPLAYER_PID" ]]; then
    kill "$REPLAYER_PID" 2>/dev/null || true
    wait "$REPLAYER_PID" 2>/dev/null || true
  fi
  if [[ -f "$HOSTS_BACKUP" ]]; then
    cp "$HOSTS_BACKUP" /etc/hosts
    rm -f "$HOSTS_BACKUP"
  fi
}
trap cleanup EXIT INT TERM

# Route discord.com & gateway.discord.gg to the local mock replayer ONLY for this run.
printf "\n127.0.0.1 discord.com gateway.discord.gg # discord-bench-temp\n" >> /etc/hosts

ulimit -n 65536 || true

taskset -c "$REPLAYER_CORES" "$HARNESS_BIN" replay \
  --trace "$TRACE" \
  --listen 127.0.0.1:8080 \
  --tls-listen 127.0.0.1:443 \
  --cert "${CERTS_DIR}/server.crt" \
  --key "${CERTS_DIR}/server.key" \
  --public-ws-url wss://gateway.discord.gg \
  --shards "$SHARDS" \
  --max-concurrency 16 \
  --speed "$SPEED" \
  > "${SCRIPT_DIR}/replayer-${RUNTIME}-${LIB}.log" 2>&1 &
REPLAYER_PID=$!

for _ in $(seq 1 30); do
  if curl -fsS http://127.0.0.1:8080/bench/stats >/dev/null 2>&1; then
    break
  fi
  sleep 0.2
done

cd "$SCRIPT_DIR"
export NODE_EXTRA_CA_CERTS="${CERTS_DIR}/ca.crt"
export TOKEN="MTIzNDU2Nzg5MDEyMzQ1Njc4.MockTs.MockHmacSignatureForLocalBenchOnly"

taskset -c "$CLIENT_CORES" "$RUNTIME" ./dist/index.js "${LIB}.js" \
  --shards "$SHARDS" \
  --shards-per-worker "$SPW" \
  --intents 53608191 \
  --duration-sec "$DURATION" \
  --wave-size "$WAVE_SIZE" \
  --wave-interval-ms "$WAVE_INTERVAL_MS" \
  --stop-on-finish
