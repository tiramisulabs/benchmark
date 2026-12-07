import 'dotenv/config';
import { Client } from 'oceanic.js';
import { emitMemoryUsage, readWorkerConfig } from './worker-env.js';

const cfg = readWorkerConfig();
const parity = cfg.cacheProfile === 'parity';
emitMemoryUsage(cfg.workerId, 0);

const client = new Client({
    auth: `Bot ${cfg.token}`,
    disableCache: false,
    gateway: {
        intents: cfg.intents,
        firstShardID: cfg.shardStart,
        lastShardID: cfg.shardEnd - 1,
        maxShards: cfg.totalShards
    },
    collectionLimits: {
        messages: 0,
        auditLogEntries: 0,
        autoModerationRules: 0,
        ...(parity ? {} : { channels: 0, roles: 0 }),
        emojis: 0,
        groupChannels: 0,
        guildThreads: 0,
        integrations: 0,
        invites: 0,
        members: 0,
        privateChannels: 0,
        scheduledEvents: 0,
        stageInstances: 0,
        stickers: 0,
        unavailableGuilds: 0,
        users: 0,
        voiceMembers: 0,
        voiceStates: 0
    }
});

client.on('error', () => {
    //
});

void client.connect();

setInterval(() => {
    const guilds = [...client.guilds.values()];
    emitMemoryUsage(cfg.workerId, guilds.length);
}, 5e3);
