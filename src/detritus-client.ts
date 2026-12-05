import 'dotenv/config';
import { ClusterClient } from 'detritus-client';
import { emitMemoryUsage, readWorkerConfig } from './worker-env.js';

const cfg = readWorkerConfig();
const parity = cfg.cacheProfile === 'parity';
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
        channels: parity,
        roles: parity,
        applicationCommandPermissions: false,
        applicationEmojis: false,
        applications: false,
        autoModerationRules: false,
        connectedAccounts: false,
        emojis: false,
        guildScheduledEvents: false,
        interactions: false,
        members: false,
        messages: false,
        presences: false,
        relationships: false,
        sessions: false,
        soundboardSounds: false,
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
        totalGuilds += shard.guilds.size;
    }
    emitMemoryUsage(cfg.workerId, totalGuilds);
}, 5e3);
