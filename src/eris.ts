import 'dotenv/config';
import { Client, type Guild } from 'eris';
import { emitMemoryUsage, readWorkerConfig } from './worker-env.js';

const cfg = readWorkerConfig();
const parity = cfg.cacheProfile === 'parity';
emitMemoryUsage(cfg.workerId, 0);

const client = new Client(`Bot ${cfg.token}`, {
    intents: cfg.intents,
    firstShardID: cfg.shardStart,
    lastShardID: cfg.shardEnd - 1,
    maxShards: cfg.totalShards,
    messageLimit: 0
});

client.privateChannels.limit = 0;
client.unavailableGuilds.limit = 0;
client.users.limit = 0;
client.voiceConnections.limit = 0;

function trimGuild(guild: Guild): void {
    guild.voiceStates.clear();
    guild.threads.clear();
    guild.members.clear();
    guild.events.clear();
    guild.stageInstances.clear();

    guild.voiceStates.limit = 0;
    guild.threads.limit = 0;
    guild.members.limit = 0;
    guild.events.limit = 0;
    guild.stageInstances.limit = 0;

    if (!parity) {
        guild.channels.clear();
        guild.roles.clear();
        guild.channels.limit = 0;
        guild.roles.limit = 0;
    }
}

client.on('guildCreate', trimGuild);
client.on('ready', () => {
    for (const [, guild] of client.guilds) {
        trimGuild(guild);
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
