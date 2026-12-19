# Seyfert 288-Shard Benchmark

Deterministic record-and-replay benchmark comparing **Seyfert**, **Detritus**, **Eris**, **Oceanic**, and **discord.js** under the exact same 288-shard, 281,374-guild production Discord Gateway capture across 36 workers (8 shards/worker) on **Node.js 22.23.5**, **Bun 1.4.5**, and **Bun 1.5.0 (AOT compiled binary)** — measured in both **Minimal** (guilds-only) and **Same Cache / Parity** (`guilds + channels + roles + overwrites`) configurations.

Live charts: https://seyfert.dev/benchmark

## Why Record & Replay?

Running 288 live shards sequentially against Discord introduces minute-to-minute traffic variance, Cloudflare edge jitter, reconnect noise, and `IDENTIFY` session limits.

Instead, [`harness/`](./harness) is a standalone Go Discord Gateway v10 recorder and mock replayer:

1. **`discord-bench record`** connects to all 288 shards once (respecting `max_concurrency=16` buckets and handling `zlib-stream`, heartbeats, and `RESUME`), writing one binary trace file per shard (`shards/shard-000.bin` .. `shard-287.bin`).
2. **`discord-bench replay`** serves both the Discord REST boot endpoints (`/api/v*/gateway/bot`, `/users/@me`, `/applications/@me`) and a full Gateway v10 WebSocket state machine (`OP 10 HELLO`, `OP 2 IDENTIFY`, `OP 1/11 HEARTBEAT`, `OP 6 RESUME`, `OP 7 RECONNECT`, `OP 9 INVALID_SESSION`, optional `zlib-stream`/`zstd-stream`) over local HTTPS/WSS (`discord.com` + `gateway.discord.gg` via local CA).
3. Every library runs in complete isolation against the exact same **349,040 events (8.56 GB uncompressed, base-2)**, in the exact same order, with identical timing.

*(Raw guild traces and bot tokens are never committed to this repository; only the harness source, runner, and aggregate numeric telemetry under [`results/`](./results) are published.)*

## Results (288 shards, 36 workers × 8, 281,374 guilds)

Hardware: Hetzner AX baremetal — AMD Ryzen 7 PRO 8700GE (8c/16t), 64 GB RAM, Ubuntu 24.04.5 LTS.  
Isolation: Go replayer pinned to cores `0–3`; benchmarked client (36 workers) pinned to cores `4–15`.  
All 21 runs (12 minimal + 9 parity; `discord.js` is identical in both profiles because channels and roles are mandatory) completed `288/288` shards, `281,374` guilds cached, `349,040` events, `0` crashes, `0` resumes, `0` zombie timeouts, `0` unexpected REST calls, and `compress: none`.

### Minimal Cache (guilds only where supported)

#### Node.js 22.23.5

| Library | Steady PSS (median) | Steady RSS (median) | Steady Heap (median) | Boot Peak PSS | Boot Peak CPU | Boot Worst Lag p99 | vs Seyfert (PSS) |
|---|---:|---:|---:|---:|---:|---:|---:|
| **Seyfert** `6.1.0` | **2.05 GB** | **3.86 GB** | **997 MB** | **2.32 GB** | **95.8%** | **12.3 ms** | 1.00× |
| **Detritus** `1.0.0-rc.1` | 3.25 GB | 5.10 GB | 1.94 GB | 3.99 GB | 115.4% | 67.8 ms | 1.58× |
| **Eris** `0.18.0` | 4.02 GB | 5.73 GB | 2.98 GB | 4.32 GB | 135.4% | 67.0 ms | 1.96× |
| **Oceanic** `1.15.0` | 4.64 GB | 6.54 GB | 3.53 GB | 4.90 GB | 161.4% | 93.0 ms | 2.26× |
| **discord.js** `14.28.1` | 23.33 GB | 25.13 GB | 21.24 GB | 23.61 GB | 375.5% | 185.1 ms | **11.39×** |

#### Bun 1.4.5 / Bun 1.5.0 AOT

Seyfert is the only benchmarked library with first-class Bun AOT support (`bun seyfert compile ./src/seyfert.ts --outfile ./dist/seyfert-aot` — 83 MB standalone binary, 0.86s compile). Ratios stay anchored to standard `Seyfert` on Bun 1.4.5 (`1.00×`); **Seyfert (AOT)** runs at **0.65×** of Bun 1.4.5 Seyfert (**22.26×** lighter than `discord.js`).

| Library | Steady PSS (median) | Steady RSS (median) | Steady Heap (median) | Boot Peak PSS | Boot Peak CPU | Boot Worst Lag p99 | vs Seyfert (PSS) |
|---|---:|---:|---:|---:|---:|---:|---:|
| **Seyfert (AOT)** `6.2.0` (`#501`/`#503`, Bun 1.5.0) | **1.20 GB** | **2.30 GB** | **575 MB** | **1.19 GB** | **46.2%** | 10.86 ms\* | **0.65×** |
| **Seyfert** `6.1.0` (Bun 1.4.5) | 1.84 GB | 3.31 GB | 737 MB | 1.89 GB | 69.9% | **1.05 ms** | 1.00× |
| **Detritus** `1.0.0-rc.1` | 2.48 GB | 4.05 GB | 1.19 GB | 2.55 GB | 75.2% | 2.12 ms | 1.35× |
| **Oceanic** `1.15.0` | 5.02 GB | 6.59 GB | 2.50 GB | 5.08 GB | 136.4% | 8.27 ms | 2.73× |
| **Eris** `0.18.0` | 5.27 GB | 6.78 GB | 2.66 GB | 5.34 GB | 112.7% | 3.96 ms | 2.87× |
| **discord.js** `14.28.1` | 26.74 GB | 28.26 GB | 19.73 GB | 26.92 GB | 223.9% | 11.1 ms | **14.56×** (22.26× vs AOT) |

### Same Cache / Parity (`guilds + channels + roles + overwrites`)

Every client retains the same entities that `discord.js` cannot disable (~281k guilds, ~10.8M channels, ~10.1M roles, and channel permission overwrites).

#### Node.js 22.23.5

| Library | Steady PSS (median) | Steady RSS (median) | Steady Heap (median) | Boot Peak PSS | Boot Peak CPU | Boot Worst Lag p99 | vs Seyfert (PSS) |
|---|---:|---:|---:|---:|---:|---:|---:|
| **Seyfert** `6.2.0` (`#501`/`#503`) | **14.53 GB** | **16.33 GB** | **13.24 GB** | **14.72 GB** | 223.5% | **43.2 ms** | 1.00× |
| **Eris** `0.18.0` | 17.32 GB | 19.03 GB | 16.01 GB | 17.51 GB | **213.0%** | 78.5 ms | 1.19× |
| **Detritus** `1.0.0-rc.1` | 18.99 GB | 20.84 GB | 14.31 GB | 19.65 GB | 273.8% | 191.9 ms | 1.31× |
| **discord.js** `14.28.1` | 23.33 GB | 25.13 GB | 21.24 GB | 23.61 GB | 375.5% | 185.1 ms | 1.61× |
| **Oceanic** `1.15.0` | 24.30 GB | 26.20 GB | 22.69 GB | 24.48 GB | 272.2% | 161.7 ms | 1.67× |

#### Bun 1.4.5 / Bun 1.5.0 AOT

With full cache parity, **Seyfert (AOT)** cuts Steady PSS to **13.30 GB** — **1.24 GB** below Node 22 (`14.53 GB`), **2.13 GB** below Bun 1.4.5 (`15.43 GB`), and **2.01×** lighter than `discord.js` (`26.74 GB`).

| Library | Steady PSS (median) | Steady RSS (median) | Steady Heap (median) | Boot Peak PSS | Boot Peak CPU | Boot Worst Lag p99 | vs Seyfert (PSS) |
|---|---:|---:|---:|---:|---:|---:|---:|
| **Seyfert (AOT)** `6.2.0` (`#501`/`#503`, Bun 1.5.0) | **13.30 GB** | **14.39 GB** | **10.34 GB** | **13.30 GB** | **105.0%** | 14.16 ms\* | **0.86×** |
| **Seyfert** `6.2.0` (`#501`/`#503`, Bun 1.4.5) | 15.43 GB | 16.88 GB | 11.67 GB | 15.52 GB | 155.3% | 7.71 ms | 1.00× |
| **Detritus** `1.0.0-rc.1` | 20.79 GB | 22.36 GB | 15.98 GB | 20.92 GB | 172.3% | **5.99 ms** | 1.35× |
| **Eris** `0.18.0` | 22.12 GB | 23.63 GB | 16.15 GB | 22.17 GB | 166.1% | 7.91 ms | 1.43× |
| **Oceanic** `1.15.0` | 26.19 GB | 27.77 GB | 20.53 GB | 26.23 GB | 204.1% | 11.3 ms | 1.70× |
| **discord.js** `14.28.1` | 26.74 GB | 28.26 GB | 19.73 GB | 26.92 GB | 223.9% | 11.1 ms | 1.73× (2.01× vs AOT) |

## Methodology Notes & Caveats

- **Units:** All memory figures use base-2 (`1 GB = 1024 MB`, `1 MB = 1024² bytes`). **PSS** (Proportional Set Size from `/proc/<pid>/smaps_rollup`) measures real physical RAM across all 36 worker processes without counting the shared Node/Bun binary 36 times; **RSS** is the unadjusted sum across processes.
- **Intents:** `53608191` — all standard Gateway v10 intents plus `GUILD_MEMBERS` and `MESSAGE_CONTENT` (excluding `GUILD_PRESENCES`).
- **Cache profiles:**
  - **`minimal` (default):** Guilds only across Seyfert, Detritus (`1.0.0-rc.1` from the `beta` dist-tag / `0.16.4` branch, which supports modern Discord API structures including forums, media channels, flags, and role colors), Eris (clears guild sub-caches and sets `.limit = 0` on `guildCreate` / `ready`), and Oceanic. `discord.js` does not allow disabling `GuildChannelManager` (~10.8M channels) or `RoleManager` (~10.1M roles), which is the main driver of its 23–27 GB footprint.
  - **`parity` (`CACHE_PROFILE=parity`):** Guilds + channels + roles + permission overwrites enabled on all five clients. Seyfert stores raw entries in `MemoryAdapter` (`buckets` + hybrid `relationships`) and reads via `valuesRaw()` rather than eagerly hydrating class instances.
- **Excluded libraries:**
  - **`discordeno`:** Does not ship a built-in cache by default (requires an external cache plugin or custom proxy), so there is no comparable out-of-the-box gateway cache footprint to measure.
- **Bun 1.5.0 AOT compilation:** Seyfert AOT runs were compiled from Seyfert `6.2.0` (with PR `#501` + `#503`) using `bun seyfert compile ./src/seyfert.ts --outfile ./dist/seyfert-aot` (83 MB standalone binary, 0.86s compile). A Bun 1.5.0 JIT minimal reference run is also published under [`results/bun-1.5/`](./results/bun-1.5) (`1.77 GB` Steady PSS, `2.98 GB` Steady RSS, `744 MB` Steady Heap, `1.80 GB` Boot Peak PSS, `61.8%` Boot Peak CPU), isolating the AOT gain directly: **-31.9% Steady PSS** (`1.20 GB` vs `1.77 GB`) and **-25.2% Boot Peak CPU** (`46.2%` vs `61.8%`) over Bun 1.5.0 JIT.
- **\*Bun 1.5.0 event-loop lag floor:** `monitorEventLoopDelay({ resolution: 10 })` in Bun 1.5.0 reports a `+10 ms` baseline floor on both JIT (`10.80 ms` steady avg) and AOT (`10.80–10.81 ms` steady avg), matching Bun 1.4.5's `0.81–0.82 ms` steady lag once the 10 ms resolution floor is accounted for.
- **Transport compression:** All 5 clients negotiated `compress: none` (explicitly setting `compress: false` on Detritus to match the defaults of the other four). Production Discord connections typically enable `zlib-stream` or `zstd-stream`, which adds per-shard inflate state and CPU.
- **Scope:** Boot spans 18 waves (`2 workers = 16 shards` every `5s`, matching `max_concurrency=16`) followed by 10 minutes of steady-state replay (`~67k` post-boot events) with zero REST calls and zero forced reconnects.

## Running It Yourself

```bash
# 1. Build the Go harness and run its protocol/compression tests
cd harness
go test -v ./...
go build -o discord-bench ./cmd/discord-bench
cd ..

# 2. Record a trace from your own bot token (never commit traces/ or .token)
DISCORD_TOKEN="..." ./harness/discord-bench record \
  --out ./traces/my-trace \
  --shards 288 \
  --duration 10m

# 3. Install JS dependencies and compile benchmark adapters
bun install
npx tsc

# 4. Run a library benchmark on Linux (requires root for temporary /etc/hosts + port 443)
chmod +x ./run-bench.sh
./run-bench.sh node seyfert 288 8 ./traces/my-trace
./run-bench.sh bun seyfert 288 8 ./traces/my-trace

# Optional: run with full cache parity (guilds + channels + roles + overwrites)
CACHE_PROFILE=parity ./run-bench.sh node seyfert 288 8 ./traces/my-trace
CACHE_PROFILE=parity ./run-bench.sh bun seyfert 288 8 ./traces/my-trace
```

### Running a compiled Bun AOT worker

```bash
# Compile Seyfert into a standalone Bun 1.5+ AOT binary
bun seyfert compile ./src/seyfert.ts --outfile ./dist/seyfert-aot

# Run the compiled worker binary directly (minimal and parity profiles)
RUNTIME_LABEL=bun-1.5-aot WORKER_BIN=./dist/seyfert-aot \
  ./run-bench.sh bun seyfert 288 8 ./traces/my-trace

CACHE_PROFILE=parity RUNTIME_LABEL=bun-1.5-aot WORKER_BIN=./dist/seyfert-aot \
  ./run-bench.sh bun seyfert 288 8 ./traces/my-trace
```
