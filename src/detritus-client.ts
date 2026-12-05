import 'dotenv/config';
import { ClusterClient } from 'detritus-client';
import { emitMemoryUsage, readWorkerConfig } from './worker-env.js';

const cfg = readWorkerConfig();
emitMemoryUsage(cfg.workerId, 0);

const client = new ClusterClient(cfg.token, {
    gateway: {
        intents: cfg.intents,
        compress: false
    },
    shardCount: cfg.totalShards,
    shards: [cfg.shardStart, cfg.shardEnd - 1],
    cache: {
        guilds: true,
        applications: false,
        channels: false,
        connectedAccounts: false,
        emojis: false,
        interactions: false,
        members: false,
        messages: false,
        notes: false,
        presences: false,
        relationships: false,
        roles: false,
        sessions: false,
        stageInstances: false,
        stickers: false,
        typings: false,
        users: false,
        voiceCalls: false,
        voiceConnections: false,
        voiceStates: false
    }
});

client.on('warn', () => {
    //
});

void client.run();

setInterval(() => {
    let totalGuilds = 0;
    for (const [, shard] of client.shards) {
        totalGuilds += shard.guilds.toArray().length;
    }
    emitMemoryUsage(cfg.workerId, totalGuilds);
}, 5e3);
