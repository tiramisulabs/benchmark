package recorder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"discord-bench/internal/compress"
	"discord-bench/internal/trace"
	"github.com/gorilla/websocket"
)

const (
	// All standard Discord Gateway v10 intents + GUILD_MEMBERS (1<<1) + MESSAGE_CONTENT (1<<15).
	// Explicitly excludes GUILD_PRESENCES (1<<8).
	DefaultIntents = (1 << 0) | // GUILDS
		(1 << 1) | // GUILD_MEMBERS (privileged)
		(1 << 2) | // GUILD_MODERATION
		(1 << 3) | // GUILD_EXPRESSIONS
		(1 << 4) | // GUILD_INTEGRATIONS
		(1 << 5) | // GUILD_WEBHOOKS
		(1 << 6) | // GUILD_INVITES
		(1 << 7) | // GUILD_VOICE_STATES
		(1 << 9) | // GUILD_MESSAGES
		(1 << 10) | // GUILD_MESSAGE_REACTIONS
		(1 << 11) | // GUILD_MESSAGE_TYPING
		(1 << 12) | // DIRECT_MESSAGES
		(1 << 13) | // DIRECT_MESSAGE_REACTIONS
		(1 << 14) | // DIRECT_MESSAGE_TYPING
		(1 << 15) | // MESSAGE_CONTENT (privileged)
		(1 << 16) | // GUILD_SCHEDULED_EVENTS
		(1 << 20) | // AUTO_MODERATION_CONFIGURATION
		(1 << 21) | // AUTO_MODERATION_EXECUTION
		(1 << 24) | // GUILD_MESSAGE_POLLS
		(1 << 25) // DIRECT_MESSAGE_POLLS
)

type Config struct {
	Token          string
	APIBaseURL     string        // default https://discord.com/api/v10
	GatewayURL     string        // optional override; otherwise from /gateway/bot
	OutDir         string
	NumShards      int           // 0 = use /gateway/bot recommended shards
	ShardIDs       []int         // optional subset (e.g. [0] for smoke test)
	MaxConcurrency int           // 0 = use /gateway/bot max_concurrency
	Intents        int
	SteadyDuration time.Duration // duration to record AFTER all shards finish initial guild burst
	IdentifyGap    time.Duration // default 5500ms per bucket
	BurstIdleLimit time.Duration // default 30s without a pending guild marks burst done
	NoCompress     bool          // disable zlib-stream (mostly for tests)
}

type gatewayEnvelope struct {
	Op int             `json:"op"`
	T  string          `json:"t,omitempty"`
	S  *uint32         `json:"s,omitempty"`
	D  json.RawMessage `json:"d"`
}

type helloData struct {
	HeartbeatInterval int `json:"heartbeat_interval"`
}

type readyData struct {
	SessionID        string `json:"session_id"`
	ResumeGatewayURL string `json:"resume_gateway_url"`
	Guilds           []struct {
		ID          string `json:"id"`
		Unavailable bool   `json:"unavailable"`
	} `json:"guilds"`
}

type guildIDOnly struct {
	ID string `json:"id"`
}

type gatewayBotResp struct {
	URL               string `json:"url"`
	Shards            int    `json:"shards"`
	SessionStartLimit struct {
		Total          int `json:"total"`
		Remaining      int `json:"remaining"`
		ResetAfter     int `json:"reset_after"`
		MaxConcurrency int `json:"max_concurrency"`
	} `json:"session_start_limit"`
}

type bucketLimiter struct {
	mu      []sync.Mutex
	last    []time.Time
	spacing time.Duration
}

func newBucketLimiter(maxConcurrency int, spacing time.Duration) *bucketLimiter {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	return &bucketLimiter{
		mu:      make([]sync.Mutex, maxConcurrency),
		last:    make([]time.Time, maxConcurrency),
		spacing: spacing,
	}
}

func (b *bucketLimiter) Wait(ctx context.Context, shardID int) error {
	idx := shardID % len(b.mu)
	b.mu[idx].Lock()
	defer b.mu[idx].Unlock()

	if !b.last[idx].IsZero() {
		wait := b.spacing - time.Since(b.last[idx])
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	b.last[idx] = time.Now()
	return nil
}

type Recorder struct {
	cfg            Config
	startTime      time.Time
	gatewayBaseURL string
	limiter        *bucketLimiter

	totalEvents atomic.Uint64
	totalBytes  atomic.Uint64
	readyCount  atomic.Int32
	burstCount  atomic.Int32
	connCount   atomic.Int32
	resumeCount atomic.Int64

	statsMu sync.Mutex
	stats   map[int]*trace.ShardStats

	fatalOnce sync.Once
	fatalErr  error
}

func Run(ctx context.Context, cfg Config) (*trace.Meta, error) {
	if cfg.Token == "" {
		return nil, errors.New("token is required")
	}
	cfg.Token = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cfg.Token), "Bot "))
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = "https://discord.com/api/v10"
	}
	if cfg.Intents == 0 {
		cfg.Intents = DefaultIntents
	}
	if cfg.SteadyDuration == 0 {
		cfg.SteadyDuration = 10 * time.Minute
	}
	if cfg.IdentifyGap == 0 {
		cfg.IdentifyGap = 5500 * time.Millisecond
	}
	if cfg.BurstIdleLimit == 0 {
		cfg.BurstIdleLimit = 30 * time.Second
	}

	gwRaw, err := fetchDiscordJSON(ctx, cfg.APIBaseURL+"/gateway/bot", cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("fetch /gateway/bot: %w", err)
	}
	var gwBot gatewayBotResp
	if err := json.Unmarshal(gwRaw, &gwBot); err != nil {
		return nil, fmt.Errorf("parse /gateway/bot: %w", err)
	}
	userRaw, err := fetchDiscordJSON(ctx, cfg.APIBaseURL+"/users/@me", cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("fetch /users/@me: %w", err)
	}
	appRaw, err := fetchDiscordJSON(ctx, cfg.APIBaseURL+"/applications/@me", cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("fetch /applications/@me: %w", err)
	}

	numShards := cfg.NumShards
	if numShards <= 0 {
		numShards = gwBot.Shards
	}
	maxConc := cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = gwBot.SessionStartLimit.MaxConcurrency
	}
	if maxConc <= 0 {
		maxConc = 1
	}

	shardIDs := cfg.ShardIDs
	if len(shardIDs) == 0 {
		shardIDs = make([]int, numShards)
		for i := 0; i < numShards; i++ {
			shardIDs[i] = i
		}
	} else {
		sort.Ints(shardIDs)
	}

	gwURL := cfg.GatewayURL
	if gwURL == "" {
		gwURL = gwBot.URL
	}

	r := &Recorder{
		cfg:            cfg,
		startTime:      time.Now(),
		gatewayBaseURL: strings.TrimRight(gwURL, "/"),
		limiter:        newBucketLimiter(maxConc, cfg.IdentifyGap),
		stats:          make(map[int]*trace.ShardStats, len(shardIDs)),
	}
	r.cfg.NumShards = numShards
	r.cfg.MaxConcurrency = maxConc

	for _, id := range shardIDs {
		r.stats[id] = &trace.ShardStats{ShardID: id}
	}

	log.Printf("recorder: starting capture | total_shards=%d recording=%d max_concurrency=%d intents=%d steady=%s out=%s",
		numShards, len(shardIDs), maxConc, cfg.Intents, cfg.SteadyDuration, cfg.OutDir)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var steadyStartMs atomic.Int64
	burstNotify := make(chan struct{}, len(shardIDs)+1)

	// Coordinator: starts steady-state timer as soon as all shards finish burst, logs progress every 5s.
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		var lastEvents uint64
		lastTime := time.Now()
		var steadyTimer *time.Timer
		var steadyTimerC <-chan time.Time

		startSteadyIfReady := func() {
			if steadyTimer == nil && int(r.burstCount.Load()) >= len(shardIDs) {
				ms := time.Since(r.startTime).Milliseconds()
				steadyStartMs.Store(ms)
				steadyTimer = time.NewTimer(cfg.SteadyDuration)
				steadyTimerC = steadyTimer.C
				log.Printf("recorder: ALL %d shards finished guild burst at t=%dms; starting %s steady-state capture",
					len(shardIDs), ms, cfg.SteadyDuration)
			}
		}

		for {
			select {
			case <-runCtx.Done():
				if steadyTimer != nil {
					steadyTimer.Stop()
				}
				return
			case <-burstNotify:
				startSteadyIfReady()
			case <-steadyTimerC:
				log.Printf("recorder: steady-state duration (%s) complete; stopping all shards cleanly", cfg.SteadyDuration)
				cancel()
				return
			case now := <-ticker.C:
				startSteadyIfReady()
				ev := r.totalEvents.Load()
				dt := now.Sub(lastTime).Seconds()
				rate := 0.0
				if dt > 0 {
					rate = float64(ev-lastEvents) / dt
				}
				lastEvents = ev
				lastTime = now

				ready := int(r.readyCount.Load())
				burst := int(r.burstCount.Load())
				conn := int(r.connCount.Load())
				mb := float64(r.totalBytes.Load()) / (1024 * 1024)

				steadyNote := "booting"
				if s := steadyStartMs.Load(); s > 0 {
					rem := cfg.SteadyDuration - time.Duration(time.Since(r.startTime).Milliseconds()-s)*time.Millisecond
					if rem < 0 {
						rem = 0
					}
					steadyNote = fmt.Sprintf("steady remaining=%s", rem.Round(time.Second))
				}

				log.Printf("recorder: conn=%d/%d ready=%d/%d burst_done=%d/%d events=%d (%.0f/s) size=%.1fMB resumes=%d [%s]",
					conn, len(shardIDs), ready, len(shardIDs), burst, len(shardIDs),
					ev, rate, mb, r.resumeCount.Load(), steadyNote)
			}
		}
	}()

	var wg sync.WaitGroup
	for _, id := range shardIDs {
		wg.Add(1)
		go func(shardID int) {
			defer wg.Done()
			r.runShard(runCtx, cancel, shardID, burstNotify)
		}(id)
	}
	wg.Wait()

	endMs := time.Since(r.startTime).Milliseconds()
	meta := &trace.Meta{
		RecordedAt:       time.Now().UTC().Format(time.RFC3339),
		NumShards:        numShards,
		RecordedShards:   shardIDs,
		MaxConcurrency:   maxConc,
		Intents:          cfg.Intents,
		SteadyDurationMs: cfg.SteadyDuration.Milliseconds(),
		SteadyStartMs:    steadyStartMs.Load(),
		SteadyEndMs:      endMs,
		GatewayBot:       gwRaw,
		UserMe:           userRaw,
		ApplicationMe:    appRaw,
		ShardStats:       r.stats,
	}
	if err := trace.WriteMeta(cfg.OutDir, meta); err != nil {
		return meta, fmt.Errorf("write meta.json: %w", err)
	}
	if r.fatalErr != nil {
		return meta, r.fatalErr
	}
	return meta, nil
}

func (r *Recorder) setFatal(cancel context.CancelFunc, err error) {
	r.fatalOnce.Do(func() {
		r.fatalErr = err
		log.Printf("recorder: FATAL: %v", err)
		cancel()
	})
}

func (r *Recorder) runShard(ctx context.Context, cancel context.CancelFunc, shardID int, burstNotify chan<- struct{}) {
	writer, err := trace.NewShardWriter(r.cfg.OutDir, shardID, r.cfg.NumShards)
	if err != nil {
		r.setFatal(cancel, fmt.Errorf("shard %d open writer: %w", shardID, err))
		return
	}
	defer func() {
		if err := writer.Close(); err != nil {
			log.Printf("shard %d: close writer error: %v", shardID, err)
		}
	}()

	var (
		sessionID     string
		resumeURL     string
		discordSeq    atomic.Uint32
		cleanSeq      uint32
		hasReady      bool
		burstDone     bool
		pendingGuilds = make(map[string]struct{})
		lastPendingAt time.Time
		shardStats    = r.stats[shardID]
		outBuf        bytes.Buffer
		shouldResume  bool
	)

	markReady := func() {
		if !hasReady {
			hasReady = true
			r.readyCount.Add(1)
		}
	}
	markBurstDone := func() {
		if !burstDone {
			burstDone = true
			r.statsMu.Lock()
			shardStats.GuildBurstEndMs = time.Since(r.startTime).Milliseconds()
			r.statsMu.Unlock()
			r.burstCount.Add(1)
			select {
			case burstNotify <- struct{}{}:
			default:
			}
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}

		resuming := shouldResume && sessionID != "" && resumeURL != ""
		if !resuming {
			if err := r.limiter.Wait(ctx, shardID); err != nil {
				return
			}
		}

		targetBase := r.gatewayBaseURL
		if resuming {
			targetBase = strings.TrimRight(resumeURL, "/")
		}
		wsURL := buildGatewayWSURL(targetBase, !r.cfg.NoCompress)

		dialer := websocket.Dialer{
			HandshakeTimeout: 20 * time.Second,
			ReadBufferSize:   64 * 1024,
			WriteBufferSize:  16 * 1024,
		}
		conn, _, err := dialer.DialContext(ctx, wsURL, nil)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("shard %d: dial failed (%v), retrying in 3s", shardID, err)
			sleepCtx(ctx, 3*time.Second)
			continue
		}

		r.connCount.Add(1)
		connCtx, connCancel := context.WithCancel(ctx)
		var writeMu sync.Mutex
		writeJSON := func(v any) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			return conn.WriteJSON(v)
		}

		go func() {
			<-connCtx.Done()
			writeMu.Lock()
			_ = conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, "recording complete"),
				time.Now().Add(2*time.Second),
			)
			writeMu.Unlock()
			_ = conn.Close()
		}()

		var dec *compress.ZlibStreamDecoder
		if !r.cfg.NoCompress {
			dec = compress.NewZlibStreamDecoder()
		}

		var ackReceived atomic.Bool
		ackReceived.Store(true)
		var hbStarted bool
		shouldResume = true

		burstCheckTicker := time.NewTicker(5 * time.Second)

		readDone := false
		for !readDone {
			select {
			case <-burstCheckTicker.C:
				if hasReady && !burstDone && !lastPendingAt.IsZero() && time.Since(lastPendingAt) >= r.cfg.BurstIdleLimit {
					log.Printf("shard %d: guild burst idle (%d still unavailable), marking burst done", shardID, len(pendingGuilds))
					markBurstDone()
				}
			default:
			}

			msgType, frame, err := conn.ReadMessage()
			if err != nil {
				if ctx.Err() != nil {
					readDone = true
					break
				}
				var ce *websocket.CloseError
				if errors.As(err, &ce) {
					if isFatalCloseCode(ce.Code) {
						r.setFatal(cancel, fmt.Errorf("shard %d fatal Discord close code %d: %s", shardID, ce.Code, ce.Text))
						readDone = true
						break
					}
					if ce.Code == 4007 || ce.Code == 4009 {
						shouldResume = false
					}
					log.Printf("shard %d: ws closed code=%d text=%q (willResume=%v)", shardID, ce.Code, ce.Text, shouldResume)
				} else {
					log.Printf("shard %d: read error: %v (willResume=%v)", shardID, err, shouldResume)
				}
				readDone = true
				break
			}

			var raw []byte
			if msgType == websocket.BinaryMessage && dec != nil {
				var ok bool
				raw, ok, err = dec.Feed(frame)
				if err != nil {
					log.Printf("shard %d: zlib decode error: %v", shardID, err)
					readDone = true
					break
				}
				if !ok {
					continue
				}
			} else {
				raw = frame
			}

			var env gatewayEnvelope
			if err := json.Unmarshal(raw, &env); err != nil {
				log.Printf("shard %d: json unmarshal error: %v", shardID, err)
				continue
			}

			if env.S != nil && *env.S > 0 {
				discordSeq.Store(*env.S)
			}

			switch env.Op {
			case 10: // HELLO
				var hd helloData
				if err := json.Unmarshal(env.D, &hd); err != nil || hd.HeartbeatInterval <= 0 {
					log.Printf("shard %d: invalid HELLO: %v", shardID, err)
					readDone = true
					break
				}
				if !hbStarted {
					hbStarted = true
					go runHeartbeat(connCtx, conn, time.Duration(hd.HeartbeatInterval)*time.Millisecond, &discordSeq, &ackReceived, writeJSON)
				}
				if resuming {
					r.resumeCount.Add(1)
					r.statsMu.Lock()
					shardStats.Resumes++
					r.statsMu.Unlock()
					payload := map[string]any{
						"op": 6,
						"d": map[string]any{
							"token":      r.cfg.Token,
							"session_id": sessionID,
							"seq":        discordSeq.Load(),
						},
					}
					if err := writeJSON(payload); err != nil {
						log.Printf("shard %d: write RESUME error: %v", shardID, err)
						readDone = true
					}
				} else {
					payload := map[string]any{
						"op": 2,
						"d": map[string]any{
							"token":   r.cfg.Token,
							"intents": r.cfg.Intents,
							"shard":   [2]int{shardID, r.cfg.NumShards},
							"properties": map[string]string{
								"os":      "linux",
								"browser": "discord-bench",
								"device":  "discord-bench",
							},
							"large_threshold": 250,
						},
					}
					if err := writeJSON(payload); err != nil {
						log.Printf("shard %d: write IDENTIFY error: %v", shardID, err)
						readDone = true
					}
				}

			case 11: // HEARTBEAT_ACK
				ackReceived.Store(true)

			case 1: // Server-requested HEARTBEAT
				var seqVal any
				if s := discordSeq.Load(); s > 0 {
					seqVal = s
				}
				_ = writeJSON(map[string]any{"op": 1, "d": seqVal})

			case 7: // RECONNECT
				log.Printf("shard %d: received OP 7 RECONNECT", shardID)
				shouldResume = true
				readDone = true

			case 9: // INVALID_SESSION
				var resumable bool
				_ = json.Unmarshal(env.D, &resumable)
				log.Printf("shard %d: received OP 9 INVALID_SESSION (resumable=%v)", shardID, resumable)
				if resumable {
					shouldResume = true
				} else {
					shouldResume = false
					sessionID = ""
					resumeURL = ""
					discordSeq.Store(0)
					if hasReady {
						if err := writer.Reset(); err != nil {
							r.setFatal(cancel, fmt.Errorf("shard %d reset writer: %w", shardID, err))
							readDone = true
							break
						}
						cleanSeq = 0
						pendingGuilds = make(map[string]struct{})
						r.statsMu.Lock()
						shardStats.Events = 0
						shardStats.Bytes = 0
						shardStats.GuildsReceived = 0
						shardStats.Reidentifies++
						r.statsMu.Unlock()
					}
				}
				readDone = true

			case 0: // DISPATCH
				if env.T == "RESUMED" {
					continue
				}

				nowMs := uint64(time.Since(r.startTime).Milliseconds())
				phase := trace.PhaseSteady

				if env.T == "READY" {
					var rd readyData
					if err := json.Unmarshal(env.D, &rd); err == nil {
						sessionID = rd.SessionID
						if rd.ResumeGatewayURL != "" {
							resumeURL = rd.ResumeGatewayURL
						}
						pendingGuilds = make(map[string]struct{}, len(rd.Guilds))
						for _, g := range rd.Guilds {
							if g.Unavailable {
								pendingGuilds[g.ID] = struct{}{}
							}
						}
						lastPendingAt = time.Now()
						r.statsMu.Lock()
						shardStats.ReadyMs = int64(nowMs)
						shardStats.GuildsExpected = len(rd.Guilds)
						r.statsMu.Unlock()
						markReady()
						if len(pendingGuilds) == 0 {
							markBurstDone()
						}
					}
					phase = trace.PhaseReady
				} else if env.T == "GUILD_CREATE" && !burstDone && len(pendingGuilds) > 0 {
					var g guildIDOnly
					if err := json.Unmarshal(env.D, &g); err == nil {
						if _, ok := pendingGuilds[g.ID]; ok {
							delete(pendingGuilds, g.ID)
							lastPendingAt = time.Now()
							phase = trace.PhaseGuildBurst
							r.statsMu.Lock()
							shardStats.GuildsReceived++
							r.statsMu.Unlock()
							if len(pendingGuilds) == 0 {
								markBurstDone()
							}
						}
					}
				}

				cleanSeq++
				outBuf.Reset()
				outBuf.WriteString(`{"op":0,"t":`)
				tBytes, _ := json.Marshal(env.T)
				outBuf.Write(tBytes)
				fmt.Fprintf(&outBuf, `,"s":%d,"d":`, cleanSeq)
				outBuf.Write(env.D)
				outBuf.WriteByte('}')

				payload := outBuf.Bytes()
				if err := writer.WriteRecord(nowMs, phase, cleanSeq, payload); err != nil {
					r.setFatal(cancel, fmt.Errorf("shard %d write record: %w", shardID, err))
					readDone = true
					break
				}

				r.totalEvents.Add(1)
				r.totalBytes.Add(uint64(len(payload)))
				r.statsMu.Lock()
				shardStats.Events++
				shardStats.Bytes += uint64(len(payload))
				shardStats.LastEventMs = int64(nowMs)
				r.statsMu.Unlock()
			}
		}

		burstCheckTicker.Stop()
		connCancel()
		if dec != nil {
			dec.Close()
		}
		r.connCount.Add(-1)

		if ctx.Err() != nil {
			return
		}
		if !shouldResume {
			sleepCtx(ctx, time.Duration(1500+rand.Intn(2000))*time.Millisecond)
		} else {
			sleepCtx(ctx, 1*time.Second)
		}
	}
}

func runHeartbeat(
	ctx context.Context,
	conn *websocket.Conn,
	interval time.Duration,
	seq *atomic.Uint32,
	ackReceived *atomic.Bool,
	writeJSON func(any) error,
) {
	jitter := time.Duration(rand.Float64() * float64(interval))
	timer := time.NewTimer(jitter)
	select {
	case <-ctx.Done():
		timer.Stop()
		return
	case <-timer.C:
	}

	sendHB := func() bool {
		if !ackReceived.Swap(false) {
			_ = conn.Close()
			return false
		}
		var d any
		if s := seq.Load(); s > 0 {
			d = s
		}
		if err := writeJSON(map[string]any{"op": 1, "d": d}); err != nil {
			return false
		}
		return true
	}

	if !sendHB() {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !sendHB() {
				return
			}
		}
	}
}

func buildGatewayWSURL(base string, useZlib bool) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	q.Set("v", "10")
	q.Set("encoding", "json")
	if useZlib {
		q.Set("compress", "zlib-stream")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func isFatalCloseCode(code int) bool {
	switch code {
	case 4004, // Authentication failed
		4010, // Invalid shard
		4011, // Sharding required
		4012, // Invalid API version
		4013, // Invalid intents
		4014: // Disallowed intents
		return true
	default:
		return false
	}
}

func fetchDiscordJSON(ctx context.Context, endpoint, token string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bot "+token)
	req.Header.Set("User-Agent", "DiscordBot (https://seyfert.dev, 1.0)")

	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, endpoint, string(body))
	}
	return json.RawMessage(body), nil
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
