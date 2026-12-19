#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

RUNTIME="${1:?Usage: ./run-bench.sh <node|bun|/path/to/bin> <seyfert|seyfert-aot|discord_js|oceanic_js|eris|detritus-client> [shards=288] [spw=8] [trace=./traces/latest] [duration-sec=840] [speed=1.0] [wave-size=2] [wave-interval-ms=5000]}"
LIB="${2:?Missing library name}"
SHARDS="${3:-288}"
SPW="${4:-8}"
TRACE="${5:-${SCRIPT_DIR}/traces/latest}"
DURATION="${6:-840}"
SPEED="${7:-1.0}"
WAVE_SIZE="${8:-2}"
WAVE_INTERVAL_MS="${9:-5000}"

CERTS_DIR="${CERTS_DIR:-${SCRIPT_DIR}/certs}"
REPLAYER_CORES="${REPLAYER_CORES:-0-3}"
CLIENT_CORES="${CLIENT_CORES:-4-15}"

if [[ -n "${RUNTIME_BIN:-}" ]]; then
  ORCH_BIN="$RUNTIME_BIN"
elif [[ "$RUNTIME" == bun* && -n "${BUN_BIN:-}" ]]; then
  ORCH_BIN="$BUN_BIN"
else
  ORCH_BIN="$RUNTIME"
fi

if [[ -z "${HARNESS_BIN:-}" ]]; then
  if [[ -x "${SCRIPT_DIR}/harness/discord-bench" ]]; then
    HARNESS_BIN="${SCRIPT_DIR}/harness/discord-bench"
  elif command -v discord-bench >/dev/null 2>&1; then
    HARNESS_BIN="$(command -v discord-bench)"
  else
    echo "error: discord-bench binary not found; build it with: (cd harness && go build -o discord-bench ./cmd/discord-bench)" >&2
    exit 1
  fi
fi

if [[ ! -f "${CERTS_DIR}/server.crt" || ! -f "${CERTS_DIR}/server.key" || ! -f "${CERTS_DIR}/ca.crt" ]]; then
  "$HARNESS_BIN" gen-cert --out "$CERTS_DIR"
fi

LOG_LABEL="${RUNTIME_LABEL:-$(basename "$RUNTIME")}"
LOG_LABEL="${LOG_LABEL//\//_}"
LIB_SAFE="${LIB%.js}"
REPLAYER_LOG="${REPLAYER_LOG:-${SCRIPT_DIR}/replayer-${LOG_LABEL}-${LIB_SAFE}.log}"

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

mkdir -p "$(dirname "$REPLAYER_LOG")"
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
  > "$REPLAYER_LOG" 2>&1 &
REPLAYER_PID=$!

READY=0
for _ in $(seq 1 50); do
  if ! kill -0 "$REPLAYER_PID" 2>/dev/null; then
    echo "error: discord-bench replayer exited early; see $REPLAYER_LOG" >&2
    tail -n 30 "$REPLAYER_LOG" >&2 || true
    exit 1
  fi
  if curl -fsS http://127.0.0.1:8080/bench/stats >/dev/null 2>&1; then
    READY=1
    break
  fi
  sleep 0.2
done

if [[ "$READY" -ne 1 ]]; then
  echo "error: discord-bench replayer did not become ready; see $REPLAYER_LOG" >&2
  exit 1
fi

cd "$SCRIPT_DIR"
export NODE_EXTRA_CA_CERTS="${CERTS_DIR}/ca.crt"
export TOKEN="MTIzNDU2Nzg5MDEyMzQ1Njc4.MockTs.MockHmacSignatureForLocalBenchOnly"

if [[ -n "${WORKER_BIN:-}" ]]; then
  export WORKER_BIN
  TARGET_ARG="$LIB"
elif [[ "$LIB" != *.js && -x "${SCRIPT_DIR}/dist/${LIB}" ]]; then
  TARGET_ARG="$LIB"
else
  TARGET_ARG="${LIB%.js}.js"
fi

if [[ -n "${RESULTS_DIR:-}" ]]; then
  export RESULTS_DIR
fi
if [[ -n "${RUNTIME_LABEL:-}" ]]; then
  export RUNTIME_LABEL
fi

taskset -c "$CLIENT_CORES" "$ORCH_BIN" ./dist/index.js "$TARGET_ARG" \
  --shards "$SHARDS" \
  --shards-per-worker "$SPW" \
  --intents 53608191 \
  --duration-sec "$DURATION" \
  --wave-size "$WAVE_SIZE" \
  --wave-interval-ms "$WAVE_INTERVAL_MS" \
  --stop-on-finish
