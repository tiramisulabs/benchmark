import 'dotenv/config';
import { Options, Client } from 'discord.js';
import { emitMemoryUsage, readWorkerConfig } from './worker-env.js';

const cfg = readWorkerConfig();
emitMemoryUsage(cfg.workerId, 0);

const shards = Array.from(
    { length: cfg.shardEnd - cfg.shardStart },
    (_, i) => cfg.shardStart + i
);

const client = new Client({
    shards,
    shardCount: cfg.totalShards,
    intents: cfg.intents,
    makeCache: Options.cacheWithLimits({
        ApplicationCommandManager: 0,
        AutoModerationRuleManager: 0,
        BaseGuildEmojiManager: 0,
        DMMessageManager: 0,
        GuildBanManager: 0,
        GuildEmojiManager: 0,
        GuildForumThreadManager: 0,
        GuildInviteManager: 0,
        GuildMemberManager: 0,
        GuildMessageManager: 0,
        GuildScheduledEventManager: 0,
        GuildStickerManager: 0,
        GuildTextThreadManager: 0,
        MessageManager: 0,
        PresenceManager: 0,
        ReactionManager: 0,
        ReactionUserManager: 0,
        StageInstanceManager: 0,
        ThreadManager: 0,
        ThreadMemberManager: 0,
        UserManager: 0,
        VoiceStateManager: 0,
        ApplicationEmojiManager: 0,
        EntitlementManager: 0
        // cannot disable guilds, roles, and channels cache
    })
});

client.on('error', () => {
    //
});

void client.login(cfg.token);

setInterval(() => {
    const guilds = [...client.guilds.cache.values()];
    emitMemoryUsage(cfg.workerId, guilds.length);
}, 5e3);
