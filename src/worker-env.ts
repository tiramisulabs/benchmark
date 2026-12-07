import { monitorEventLoopDelay } from 'node:perf_hooks';

export type CacheProfile = 'minimal' | 'parity';

export interface WorkerConfig {
    workerId: number;
    shardStart: number;
    shardEnd: number; // exclusive
    totalShards: number;
    intents: number;
    token: string;
    cacheProfile: CacheProfile;
}

const elHistogram = monitorEventLoopDelay({ resolution: 10 });
elHistogram.enable();

export function readWorkerConfig(): WorkerConfig {
    const [, , intentsArg, startArg, endArg, totalArg, workerArg] = process.argv;
    const intents = Number(intentsArg ?? process.env.INTENTS ?? 53608191);
    const shardStart = Number(startArg ?? process.env.SHARD_START ?? 0);
    const shardEnd = Number(endArg ?? process.env.SHARD_END ?? 8);
    const totalShards = Number(totalArg ?? process.env.TOTAL_SHARDS ?? 288);
    const workerId = Number(workerArg ?? process.env.WORKER_ID ?? 0);
    const token = process.env.TOKEN ?? 'MTIzNDU2Nzg5MDEyMzQ1Njc4.MockTs.MockHmacSignatureForLocalBenchOnly';
    const cacheProfile: CacheProfile = process.env.CACHE_PROFILE === 'parity' ? 'parity' : 'minimal';
    return { workerId, shardStart, shardEnd, totalShards, intents, token, cacheProfile };
}

function nsToMs(ns: number): number {
    if (!Number.isFinite(ns) || ns < 0) return 0;
    return Number((ns / 1e6).toFixed(2));
}

export function emitMemoryUsage(workerId: number, guilds: number): void {
    const u = process.memoryUsage();
    const elLagMeanMs = nsToMs(elHistogram.mean);
    const elLagP99Ms = nsToMs(elHistogram.percentile(99));
    const elLagMaxMs = nsToMs(elHistogram.max);
    elHistogram.reset();

    console.log(
        `__BENCH_MEM__ ${JSON.stringify({
            worker: workerId,
            pid: process.pid,
            heapUsed: u.heapUsed,
            heapTotal: u.heapTotal,
            rss: u.rss,
            external: u.external,
            arrayBuffers: u.arrayBuffers,
            guilds,
            elLagMeanMs,
            elLagP99Ms,
            elLagMaxMs
        })}`
    );
}
