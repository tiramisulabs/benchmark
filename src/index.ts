import 'dotenv/config';
import { spawn, type ChildProcess } from 'node:child_process';
import { accessSync, constants as fsConstants, createWriteStream, mkdirSync, readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';

interface WorkerReport {
    worker: number;
    pid: number;
    heapUsed: number;
    heapTotal: number;
    rss: number;
    external: number;
    arrayBuffers: number;
    guilds: number;
    elLagMeanMs: number;
    elLagP99Ms: number;
    elLagMaxMs: number;
    updatedAt: number;
}

interface ProcMem {
    rssBytes: number;
    pssBytes: number;
    privateDirtyBytes: number;
}

interface ReplayerStats {
    connected_shards: number;
    identified_total: number;
    burst_done_shards: number;
    finished_shards: number;
    events_sent: number;
    bytes_sent: number;
    resumes_total: number;
    invalid_sessions: number;
    zombie_timeouts: number;
    unexpected_rest: number;
    compress_modes?: Record<string, number>;
}

function argVal(name: string, fallback: string): string {
    const idx = process.argv.indexOf(name);
    if (idx !== -1 && process.argv[idx + 1] !== undefined) {
        return process.argv[idx + 1]!;
    }
    return fallback;
}

const libraryFile = process.argv[2];
if (!libraryFile) {
    console.error('Usage: <node|bun> ./dist/index.js <lib.js> [--shards 288] [--shards-per-worker 8] [--intents 53608191] [--duration-sec 720] [--wave-size 2] [--wave-interval-ms 5000] [--replayer-stats http://127.0.0.1:8080/bench/stats]');
    process.exit(1);
}

const library = libraryFile.replace(/\.js$/, '');
const totalShards = Number(argVal('--shards', process.env.TOTAL_SHARDS ?? '288'));
const shardsPerWorker = Number(argVal('--shards-per-worker', process.env.SHARDS_PER_WORKER ?? '8'));
const intents = Number(argVal('--intents', process.env.INTENTS ?? '53608191'));
const durationSec = Number(argVal('--duration-sec', process.env.DURATION_SEC ?? '720'));
// Default wave pacing: 2 workers (= 16 shards) every 5000ms -> matches Discord max_concurrency=16!
const waveSize = Math.max(1, Number(argVal('--wave-size', process.env.WAVE_SIZE ?? '2')));
const waveIntervalMs = Math.max(0, Number(argVal('--wave-interval-ms', process.env.WAVE_INTERVAL_MS ?? '5000')));
const replayerStatsUrl = argVal('--replayer-stats', process.env.REPLAYER_STATS_URL ?? 'http://127.0.0.1:8080/bench/stats');
const stopOnFinish = process.argv.includes('--stop-on-finish');

// Spawn child workers using the active JS runtime executable (fixes original node-only bug).
// @ts-expect-error Bun global
const runtime: 'bun' | 'deno' | 'node' = typeof Bun !== 'undefined'
    ? 'bun'
    // @ts-expect-error Deno global
    : typeof Deno !== 'undefined'
        ? 'deno'
        : 'node';

function isExecutableFile(filePath: string): boolean {
    try {
        if (!statSync(filePath).isFile()) return false;
        accessSync(filePath, fsConstants.X_OK);
        return true;
    } catch {
        return false;
    }
}

const configuredWorkerBin = process.env.WORKER_BIN?.trim()
    ? resolve(process.cwd(), process.env.WORKER_BIN.trim())
    : null;
const distTargetPath = join(process.cwd(), 'dist', libraryFile);
const directWorkerBin = configuredWorkerBin
    ?? (!libraryFile.endsWith('.js') && isExecutableFile(distTargetPath) ? distTargetPath : null);
if (configuredWorkerBin && !isExecutableFile(configuredWorkerBin)) {
    console.error(`WORKER_BIN is not an executable file: ${configuredWorkerBin}`);
    process.exit(1);
}

const runtimeLabel = process.env.RUNTIME_LABEL?.trim() || runtime;
const resultsBase = process.env.RESULTS_DIR?.trim();
const resultsDir = resultsBase
    ? resolve(process.cwd(), process.env.RUNTIME_LABEL?.trim() ? join(resultsBase, runtimeLabel) : resultsBase)
    : join(process.cwd(), 'results', runtimeLabel);
mkdirSync(resultsDir, { recursive: true });
const cacheProfile = process.env.CACHE_PROFILE === "parity" ? "parity" : "minimal";
const tag = cacheProfile === "parity"
    ? `${library}-${totalShards}s-${shardsPerWorker}spw-parity`
    : `${library}-${totalShards}s-${shardsPerWorker}spw`;
const jsonlPath = join(resultsDir, `${tag}.jsonl`);
const summaryPath = join(resultsDir, `${tag}.summary.json`);
const outStream = createWriteStream(jsonlPath);

const workerCount = Math.ceil(totalShards / shardsPerWorker);
const workers = new Map<number, { child: ChildProcess; shardStart: number; shardEnd: number; alive: boolean; exitCode: number | null; signal: string | null }>();
const reports = new Map<number, WorkerReport>();
const prevCpuTicks = new Map<number, number>();
let prevSampleWall = performance.now();

function collectProcessTree(rootPid: number): number[] {
    const pids: number[] = [];
    const queue: number[] = [rootPid];
    const seen = new Set<number>();
    while (queue.length > 0) {
        const pid = queue.shift()!;
        if (seen.has(pid)) continue;
        seen.add(pid);
        pids.push(pid);
        try {
            const tasks = readdirSync(`/proc/${pid}/task`);
            for (const tid of tasks) {
                try {
                    const children = readFileSync(`/proc/${pid}/task/${tid}/children`, 'utf8').trim();
                    if (!children) continue;
                    for (const part of children.split(/\s+/)) {
                        const cpid = Number(part);
                        if (Number.isInteger(cpid) && cpid > 0 && !seen.has(cpid)) {
                            queue.push(cpid);
                        }
                    }
                } catch {
                    // task may exit mid-scan
                }
            }
        } catch {
            // process may exit mid-scan
        }
    }
    return pids;
}

function readProcMem(pid: number): ProcMem | null {
    try {
        const text = readFileSync(`/proc/${pid}/smaps_rollup`, 'utf8');
        let rssKb = 0;
        let pssKb = 0;
        let privDirtyKb = 0;
        for (const line of text.split('\n')) {
            if (line.startsWith('Rss:')) rssKb = parseInt(line.slice(4).trim(), 10) || 0;
            else if (line.startsWith('Pss:')) pssKb = parseInt(line.slice(4).trim(), 10) || 0;
            else if (line.startsWith('Private_Dirty:')) privDirtyKb = parseInt(line.slice(14).trim(), 10) || 0;
        }
        return { rssBytes: rssKb * 1024, pssBytes: pssKb * 1024, privateDirtyBytes: privDirtyKb * 1024 };
    } catch {
        return null;
    }
}

function readProcCpuTicks(pid: number): number | null {
    try {
        const stat = readFileSync(`/proc/${pid}/stat`, 'utf8');
        const closeParen = stat.lastIndexOf(')');
        if (closeParen === -1) return null;
        const fields = stat.slice(closeParen + 2).split(' ');
        const utime = Number(fields[11] ?? 0);
        const stime = Number(fields[12] ?? 0);
        return utime + stime;
    } catch {
        return null;
    }
}

async function fetchReplayerStats(): Promise<ReplayerStats | null> {
    if (!replayerStatsUrl) return null;
    try {
        const res = await fetch(replayerStatsUrl, { signal: AbortSignal.timeout(2000) });
        if (!res.ok) return null;
        return (await res.json()) as ReplayerStats;
    } catch {
        return null;
    }
}

function fmtMB(bytes: number): string {
    return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

function avg(arr: number[]): number {
    if (arr.length === 0) return 0;
    return arr.reduce((a, b) => a + b, 0) / arr.length;
}

function percentile(arr: number[], p: number): number {
    if (arr.length === 0) return 0;
    const sorted = [...arr].sort((a, b) => a - b);
    const idx = Math.min(sorted.length - 1, Math.floor((p / 100) * sorted.length));
    return sorted[idx]!;
}

let bootPeakPss = 0;
let bootPeakRss = 0;
let bootPeakCpuPct = 0;
let bootMaxElLagP99Ms = 0;

let peakPss = 0;
let peakRss = 0;
let peakHeapUsed = 0;
let peakCpuPct = 0;
let maxElLagP99Ms = 0;
let maxGuilds = 0;
let crashedWorkers = 0;
let allBurstDoneAtMs: number | null = null;
let allFinishedAtMs: number | null = null;

const steadyPss: number[] = [];
const steadyRss: number[] = [];
const steadyHeap: number[] = [];
const steadyCpu: number[] = [];
const steadyLagP99: number[] = [];

const startWall = Date.now();
let shuttingDown = false;

function spawnWorker(workerId: number, shardStart: number, shardEnd: number): void {
    const workerArgs = [String(intents), String(shardStart), String(shardEnd), String(totalShards), String(workerId)];
    const spawnCmd = directWorkerBin ?? process.execPath;
    const args = directWorkerBin
        ? workerArgs
        : runtime === 'deno'
            ? ['run', '-A', distTargetPath, ...workerArgs]
            : [distTargetPath, ...workerArgs];

    const child = spawn(spawnCmd, args, {
        stdio: ['ignore', 'pipe', 'pipe'],
        env: {
            ...process.env,
            INTENTS: String(intents),
            SHARD_START: String(shardStart),
            SHARD_END: String(shardEnd),
            TOTAL_SHARDS: String(totalShards),
            WORKER_ID: String(workerId)
        }
    });

    const entry = { child, shardStart, shardEnd, alive: true, exitCode: null as number | null, signal: null as string | null };
    workers.set(workerId, entry);

    let lineBuf = '';
    child.stdout?.setEncoding('utf8');
    child.stdout?.on('data', (chunk: string) => {
        lineBuf += chunk;
        let nl: number;
        while ((nl = lineBuf.indexOf('\n')) !== -1) {
            const line = lineBuf.slice(0, nl).trim();
            lineBuf = lineBuf.slice(nl + 1);
            if (line.startsWith('__BENCH_MEM__ ')) {
                try {
                    const parsed = JSON.parse(line.slice(14)) as Omit<WorkerReport, 'updatedAt'>;
                    reports.set(workerId, { ...parsed, updatedAt: Date.now() });
                } catch {
                    // ignore malformed line
                }
            }
        }
    });

    child.stderr?.setEncoding('utf8');
    child.stderr?.on('data', (chunk: string) => {
        const trimmed = chunk.trim();
        if (trimmed && !shuttingDown) {
            console.error(`[w${workerId} stderr] ${trimmed.slice(0, 300)}`);
        }
    });

    child.on('exit', (code, signal) => {
        entry.alive = false;
        entry.exitCode = code;
        entry.signal = signal;
        if (!shuttingDown) {
            crashedWorkers++;
            console.error(`[w${workerId}] exited unexpectedly code=${code} signal=${signal}`);
        }
    });
}

async function shutdown(reason: string): Promise<void> {
    if (shuttingDown) return;
    shuttingDown = true;
    const elapsedMs = Date.now() - startWall;
    const finalReplayer = await fetchReplayerStats();

    for (const [, w] of workers) {
        if (w.alive && w.child.pid) {
            for (const pid of collectProcessTree(w.child.pid)) {
                try {
                    process.kill(pid, 'SIGTERM');
                } catch {
                    // ignore
                }
            }
        }
    }
    await sleep(1500);
    for (const [, w] of workers) {
        if (w.alive && w.child.pid) {
            for (const pid of collectProcessTree(w.child.pid)) {
                try {
                    process.kill(pid, 'SIGKILL');
                } catch {
                    // ignore
                }
            }
        }
    }

    const summary = {
        library,
        cacheProfile,
        runtime: runtimeLabel,
        execPath: process.execPath,
        workerExecPath: directWorkerBin ?? process.execPath,
        workerMode: directWorkerBin ? 'binary' : 'script',
        totalShards,
        shardsPerWorker,
        workerCount,
        waveSize,
        waveIntervalMs,
        intents,
        reason,
        elapsedMs,
        bootTimeMs: allBurstDoneAtMs,
        allFinishedAtMs,
        crashedWorkers,
        maxGuildsCached: maxGuilds,
        boot: {
            peakPssBytes: bootPeakPss,
            peakRssBytes: bootPeakRss,
            peakCpuPct: Number(bootPeakCpuPct.toFixed(1)),
            maxElLagP99Ms: Number(bootMaxElLagP99Ms.toFixed(2))
        },
        steady: {
            samples: steadyPss.length,
            avgPssBytes: Math.round(avg(steadyPss)),
            p95PssBytes: Math.round(percentile(steadyPss, 95)),
            finalPssBytes: steadyPss.length > 0 ? steadyPss[steadyPss.length - 1]! : 0,
            avgRssBytes: Math.round(avg(steadyRss)),
            avgHeapUsedBytes: Math.round(avg(steadyHeap)),
            avgCpuPct: Number(avg(steadyCpu).toFixed(1)),
            avgElLagP99Ms: Number(avg(steadyLagP99).toFixed(2))
        },
        overall: {
            peakPssBytes: peakPss,
            peakRssBytes: peakRss,
            peakHeapUsedBytes: peakHeapUsed,
            peakCpuPct: Number(peakCpuPct.toFixed(1)),
            maxElLagP99Ms: Number(maxElLagP99Ms.toFixed(2))
        },
        replayer: finalReplayer
    };

    writeFileSync(summaryPath, JSON.stringify(summary, null, 2));
    outStream.end();
    console.log('\n=== SUMMARY ===');
    console.log(JSON.stringify(summary, null, 2));
    process.exit(0);
}

process.on('SIGINT', () => void shutdown('SIGINT'));
process.on('SIGTERM', () => void shutdown('SIGTERM'));

async function main(): Promise<void> {
    console.log(
        `bench: starting ${library} on ${runtimeLabel} (orch=${process.execPath} worker=${directWorkerBin ?? distTargetPath}) | shards=${totalShards} (${workerCount} workers x ${shardsPerWorker}) wave=${waveSize}/${waveIntervalMs}ms intents=${intents} duration=${durationSec}s out=${resultsDir}`
    );

    const sampler = setInterval(async () => {
        if (shuttingDown) return;
        const nowWall = performance.now();
        const dtSec = Math.max(0.1, (nowWall - prevSampleWall) / 1000);
        prevSampleWall = nowWall;

        let aliveWorkers = 0;
        let totalProcs = 0;
        let procRss = 0;
        let procPss = 0;
        let procPrivDirty = 0;
        let totalCpuPct = 0;

        for (const [, w] of workers) {
            if (!w.alive || !w.child.pid) continue;
            aliveWorkers++;
            const pids = collectProcessTree(w.child.pid);
            totalProcs += pids.length;
            for (const pid of pids) {
                const pm = readProcMem(pid);
                if (pm) {
                    procRss += pm.rssBytes;
                    procPss += pm.pssBytes;
                    procPrivDirty += pm.privateDirtyBytes;
                }
                const ticks = readProcCpuTicks(pid);
                if (ticks !== null) {
                    const prev = prevCpuTicks.get(pid) ?? 0;
                    prevCpuTicks.set(pid, ticks);
                    if (ticks >= prev) {
                        totalCpuPct += ((ticks - prev) / (100 * dtSec)) * 100;
                    }
                }
            }
        }

        let heapUsed = 0;
        let heapTotal = 0;
        let jsRss = 0;
        let guilds = 0;
        let reportingWorkers = 0;
        let worstLagP99Ms = 0;
        let sumLagP99Ms = 0;
        for (const [, rep] of reports) {
            heapUsed += rep.heapUsed;
            heapTotal += rep.heapTotal;
            jsRss += rep.rss;
            guilds += rep.guilds;
            sumLagP99Ms += rep.elLagP99Ms;
            if (rep.elLagP99Ms > worstLagP99Ms) worstLagP99Ms = rep.elLagP99Ms;
            reportingWorkers++;
        }
        const avgLagP99Ms = reportingWorkers > 0 ? sumLagP99Ms / reportingWorkers : 0;

        const repStats = await fetchReplayerStats();
        const elapsedMs = Date.now() - startWall;

        if (repStats) {
            if (allBurstDoneAtMs === null && repStats.burst_done_shards >= totalShards) {
                allBurstDoneAtMs = elapsedMs;
            }
            if (allFinishedAtMs === null && repStats.finished_shards >= totalShards) {
                allFinishedAtMs = elapsedMs;
            }
        }

        const inSteady = allBurstDoneAtMs !== null;
        if (!inSteady) {
            if (procPss > bootPeakPss) bootPeakPss = procPss;
            if (procRss > bootPeakRss) bootPeakRss = procRss;
            if (totalCpuPct > bootPeakCpuPct) bootPeakCpuPct = totalCpuPct;
            if (worstLagP99Ms > bootMaxElLagP99Ms) bootMaxElLagP99Ms = worstLagP99Ms;
        } else {
            steadyPss.push(procPss);
            steadyRss.push(procRss);
            steadyHeap.push(heapUsed);
            steadyCpu.push(totalCpuPct);
            steadyLagP99.push(avgLagP99Ms);
        }

        if (procPss > peakPss) peakPss = procPss;
        if (procRss > peakRss) peakRss = procRss;
        if (heapUsed > peakHeapUsed) peakHeapUsed = heapUsed;
        if (totalCpuPct > peakCpuPct) peakCpuPct = totalCpuPct;
        if (worstLagP99Ms > maxElLagP99Ms) maxElLagP99Ms = worstLagP99Ms;
        if (guilds > maxGuilds) maxGuilds = guilds;

        const record = {
            ts: Date.now(),
            elapsedMs,
            phase: inSteady ? 'steady' : 'boot',
            aliveWorkers,
            totalProcs,
            reportingWorkers,
            crashedWorkers,
            procPss,
            procRss,
            procPrivDirty,
            heapUsed,
            heapTotal,
            jsRss,
            cpuPct: Number(totalCpuPct.toFixed(1)),
            elLagP99AvgMs: Number(avgLagP99Ms.toFixed(2)),
            elLagP99WorstMs: Number(worstLagP99Ms.toFixed(2)),
            guilds,
            replayer: repStats
        };
        outStream.write(`${JSON.stringify(record)}\n`);

        const remSec = Math.max(0, Math.round(durationSec - elapsedMs / 1000));
        console.log(
            `[${library}/${runtimeLabel} ${inSteady ? 'STEADY' : 'BOOT'} -${remSec}s] w=${aliveWorkers}/${workerCount} pss=${fmtMB(procPss)} rss=${fmtMB(procRss)} heap=${fmtMB(heapUsed)} cpu=${totalCpuPct.toFixed(0)}% lag99=${avgLagP99Ms.toFixed(1)}ms(max ${worstLagP99Ms.toFixed(0)}ms) guilds=${guilds} rep=${repStats ? `conn:${repStats.connected_shards} burst:${repStats.burst_done_shards}/${totalShards} fin:${repStats.finished_shards} ev:${repStats.events_sent} res:${repStats.resumes_total} zomb:${repStats.zombie_timeouts}` : 'n/a'}`
        );

        if (stopOnFinish && allFinishedAtMs !== null && elapsedMs - allFinishedAtMs >= 10_000) {
            clearInterval(sampler);
            await shutdown('trace_finished');
        }
        if (elapsedMs >= durationSec * 1000) {
            clearInterval(sampler);
            await shutdown('duration_complete');
        }
    }, 5000);

    for (let w = 0; w < workerCount; w += waveSize) {
        if (shuttingDown) break;
        const endWave = Math.min(w + waveSize, workerCount);
        for (let i = w; i < endWave; i++) {
            const start = i * shardsPerWorker;
            const end = Math.min(start + shardsPerWorker, totalShards);
            spawnWorker(i, start, end);
        }
        if (waveIntervalMs > 0 && endWave < workerCount) {
            await sleep(waveIntervalMs);
        }
    }
}

void main();
