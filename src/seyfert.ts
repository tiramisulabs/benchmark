import 'dotenv/config';
import { MemoryAdapter, Client } from 'seyfert';
import { emitMemoryUsage, readWorkerConfig } from './worker-env.js';

const cfg = readWorkerConfig();
process.env.TOKEN = cfg.token;

emitMemoryUsage(cfg.workerId, 0);

const client = new Client({
    shards: {
        start: cfg.shardStart,
        end: cfg.shardEnd,
        total: cfg.totalShards
    }
});

client.setServices({
    cache: {
        disabledCache: {
            channels: true,
            overwrites: true,
            bans: true,
            emojis: true,
            members: true,
            messages: true,
            presences: true,
            roles: true,
            stageInstances: true,
            stickers: true,
            users: true,
            voiceStates: true,
            // enabled
            onPacket: false,
            guilds: false
        },
        adapter: new MemoryAdapter()
    }
});

void client.start({
    connection: {
        intents: cfg.intents
    }
});

setInterval(() => {
    const guilds = [...(client.cache.guilds?.valuesRaw() ?? [])];
    emitMemoryUsage(cfg.workerId, guilds.length);
}, 5e3);
