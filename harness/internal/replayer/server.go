package replayer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"discord-bench/internal/compress"
	"discord-bench/internal/trace"
	"github.com/gorilla/websocket"
)

type Config struct {
	TraceDir          string
	ListenAddr        string        // e.g. "127.0.0.1:8080"
	TLSListenAddr     string        // optional e.g. "127.0.0.1:443"
	TLSCertPath       string
	TLSKeyPath        string
	PublicWSURL       string        // returned by /gateway/bot and READY.resume_gateway_url
	NumShards         int           // 0 = use trace meta.NumShards (or len(RecordedShards))
	MaxConcurrency    int           // 0 = use trace meta.MaxConcurrency
	HeartbeatInterval time.Duration // default 41250ms
	Speed             float64       // 1.0 = realtime, 0 = burst (no sleep)
	BurstBoot         bool          // if true, send PhaseReady + PhaseGuildBurst without sleeps
	ReconnectAfter    time.Duration // optional deterministic OP 7 RECONNECT injection after shard READY
	ReconnectCount    int           // how many shards (0..N-1) receive OP 7 RECONNECT
}

type Stats struct {
	UptimeMs        int64             `json:"uptime_ms"`
	ConnectedShards int32             `json:"connected_shards"`
	IdentifiedTotal uint64            `json:"identified_total"`
	BurstDoneShards int32             `json:"burst_done_shards"`
	FinishedShards  int32             `json:"finished_shards"`
	EventsSent      uint64            `json:"events_sent"`
	BytesSent       uint64            `json:"bytes_sent"`
	ResumesTotal    uint64            `json:"resumes_total"`
	InvalidSessions uint64            `json:"invalid_sessions"`
	ZombieTimeouts  uint64            `json:"zombie_timeouts"`
	UnexpectedREST  uint64            `json:"unexpected_rest"`
	Op8Requests     uint64            `json:"op8_requests"`
	CompressModes   map[string]uint64 `json:"compress_modes"`
}

type sessionState struct {
	mu              sync.Mutex
	sessionID       string
	shardID         int
	clientNumShards int
	traceStartWall  time.Time
	firstRecordMs   uint64
	lastSentSeq     uint32
	seqOffset       uint32
	burstDone       bool
	finished        bool
	reconnectedOnce bool
	activeCancel    context.CancelFunc
}

type Server struct {
	cfg       Config
	meta      *trace.Meta
	startTime time.Time
	upgrader  websocket.Upgrader

	sessionsMu sync.Mutex
	sessions   map[string]*sessionState
	sessSeq    atomic.Uint64

	compMu        sync.Mutex
	compressModes map[string]uint64

	connectedShards atomic.Int32
	identifiedTotal atomic.Uint64
	burstDoneShards atomic.Int32
	finishedShards  atomic.Int32
	eventsSent      atomic.Uint64
	bytesSent       atomic.Uint64
	resumesTotal    atomic.Uint64
	invalidSessions atomic.Uint64
	zombieTimeouts  atomic.Uint64
	unexpectedREST  atomic.Uint64
	op8Requests     atomic.Uint64
}

var apiPrefixRe = regexp.MustCompile(`^/api(?:/v\d+)?(/.*)$`)

func New(cfg Config) (*Server, error) {
	meta, err := trace.ReadMeta(cfg.TraceDir)
	if err != nil {
		return nil, fmt.Errorf("read trace meta: %w", err)
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 41250 * time.Millisecond
	}
	if cfg.NumShards <= 0 {
		if len(meta.RecordedShards) > 0 && len(meta.RecordedShards) < meta.NumShards {
			cfg.NumShards = len(meta.RecordedShards)
		} else {
			cfg.NumShards = meta.NumShards
		}
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = meta.MaxConcurrency
		if cfg.MaxConcurrency <= 0 {
			cfg.MaxConcurrency = 16
		}
	}
	if cfg.PublicWSURL == "" {
		if cfg.TLSListenAddr != "" {
			cfg.PublicWSURL = "wss://gateway.discord.gg"
		} else {
			addr := cfg.ListenAddr
			if addr == "" {
				addr = "127.0.0.1:8080"
			}
			cfg.PublicWSURL = "ws://" + addr
		}
	}

	return &Server{
		cfg:           cfg,
		meta:          meta,
		startTime:     time.Now(),
		sessions:      make(map[string]*sessionState),
		compressModes: make(map[string]uint64),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  16 * 1024,
			WriteBufferSize: 64 * 1024,
			CheckOrigin:     func(r *http.Request) bool { return true },
		},
	}, nil
}

func (s *Server) Stats() Stats {
	s.compMu.Lock()
	cm := make(map[string]uint64, len(s.compressModes))
	for k, v := range s.compressModes {
		cm[k] = v
	}
	s.compMu.Unlock()

	return Stats{
		UptimeMs:        time.Since(s.startTime).Milliseconds(),
		ConnectedShards: s.connectedShards.Load(),
		IdentifiedTotal: s.identifiedTotal.Load(),
		BurstDoneShards: s.burstDoneShards.Load(),
		FinishedShards:  s.finishedShards.Load(),
		EventsSent:      s.eventsSent.Load(),
		BytesSent:       s.bytesSent.Load(),
		ResumesTotal:    s.resumesTotal.Load(),
		InvalidSessions: s.invalidSessions.Load(),
		ZombieTimeouts:  s.zombieTimeouts.Load(),
		UnexpectedREST:  s.unexpectedREST.Load(),
		Op8Requests:     s.op8Requests.Load(),
		CompressModes:   cm,
	}
}

func (s *Server) recordCompressMode(label string) {
	s.compMu.Lock()
	s.compressModes[label]++
	s.compMu.Unlock()
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			s.handleGatewayWS(w, r)
			return
		}
		if r.URL.Path == "/bench/stats" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(s.Stats())
			return
		}
		s.handleREST(w, r)
	})
}

func (s *Server) Run(ctx context.Context) error {
	handler := s.Handler()
	errCh := make(chan error, 2)
	var servers []*http.Server

	if s.cfg.ListenAddr != "" {
		ln, err := net.Listen("tcp", s.cfg.ListenAddr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", s.cfg.ListenAddr, err)
		}
		srv := &http.Server{Handler: handler}
		servers = append(servers, srv)
		log.Printf("replayer: HTTP/WS listening on %s (public_ws=%s, shards=%d, max_concurrency=%d, speed=%.2fx)",
			s.cfg.ListenAddr, s.cfg.PublicWSURL, s.cfg.NumShards, s.cfg.MaxConcurrency, s.cfg.Speed)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	if s.cfg.TLSListenAddr != "" {
		ln, err := net.Listen("tcp", s.cfg.TLSListenAddr)
		if err != nil {
			return fmt.Errorf("listen TLS %s: %w", s.cfg.TLSListenAddr, err)
		}
		srv := &http.Server{Handler: handler}
		servers = append(servers, srv)
		log.Printf("replayer: HTTPS/WSS listening on %s (cert=%s)", s.cfg.TLSListenAddr, s.cfg.TLSCertPath)
		go func() {
			if err := srv.ServeTLS(ln, s.cfg.TLSCertPath, s.cfg.TLSKeyPath); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		var lastEv uint64
		lastT := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				st := s.Stats()
				dt := now.Sub(lastT).Seconds()
				rate := 0.0
				if dt > 0 {
					rate = float64(st.EventsSent-lastEv) / dt
				}
				lastEv = st.EventsSent
				lastT = now
				log.Printf("replayer: conn=%d burst_done=%d/%d finished=%d/%d events=%d (%.0f/s) sent=%.1fMB resumes=%d zombies=%d compress=%v",
					st.ConnectedShards, st.BurstDoneShards, s.cfg.NumShards, st.FinishedShards, s.cfg.NumShards,
					st.EventsSent, rate, float64(st.BytesSent)/(1024*1024), st.ResumesTotal, st.ZombieTimeouts, st.CompressModes)
			}
		}
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, srv := range servers {
			_ = srv.Shutdown(shutCtx)
		}
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *Server) handleREST(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-RateLimit-Limit", "1000")
	w.Header().Set("X-RateLimit-Remaining", "999")
	w.Header().Set("X-RateLimit-Reset-After", "0")
	w.Header().Set("X-RateLimit-Bucket", "mock")

	subpath := r.URL.Path
	if m := apiPrefixRe.FindStringSubmatch(r.URL.Path); len(m) == 2 {
		subpath = m[1]
	}

	switch {
	case r.Method == http.MethodGet && subpath == "/gateway/bot":
		resp := map[string]any{
			"url":    s.cfg.PublicWSURL,
			"shards": s.cfg.NumShards,
			"session_start_limit": map[string]any{
				"total":           2000,
				"remaining":       2000,
				"reset_after":     0,
				"max_concurrency": s.cfg.MaxConcurrency,
			},
		}
		_ = json.NewEncoder(w).Encode(resp)

	case r.Method == http.MethodGet && subpath == "/gateway":
		_ = json.NewEncoder(w).Encode(map[string]any{"url": s.cfg.PublicWSURL})

	case r.Method == http.MethodGet && subpath == "/users/@me":
		if len(s.meta.UserMe) > 0 {
			_, _ = w.Write(s.meta.UserMe)
		} else {
			_, _ = w.Write([]byte(`{"id":"1","username":"mock","discriminator":"0","bot":true}`))
		}

	case r.Method == http.MethodGet && (subpath == "/applications/@me" || subpath == "/oauth2/applications/@me"):
		if len(s.meta.ApplicationMe) > 0 {
			_, _ = w.Write(s.meta.ApplicationMe)
		} else {
			_, _ = w.Write([]byte(`{"id":"1","name":"mock","flags":0}`))
		}

	default:
		s.unexpectedREST.Add(1)
		log.Printf("replayer: WARN unexpected REST %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Mock endpoint not implemented","code":0}`))
	}
}

type clientPayload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d"`
}

type identifyPayload struct {
	Token    string `json:"token"`
	Intents  int    `json:"intents"`
	Compress bool   `json:"compress"`
	Shard    []int  `json:"shard"`
}

type resumePayload struct {
	Token     string `json:"token"`
	SessionID string `json:"session_id"`
	Seq       uint32 `json:"seq"`
}

func (s *Server) handleGatewayWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	s.connectedShards.Add(1)
	defer s.connectedShards.Add(-1)

	compParam := strings.TrimSpace(r.URL.Query().Get("compress"))
	compMode := compress.ParseMode(compParam)
	compLabel := "none"
	switch compMode {
	case compress.ModeZlibStream:
		compLabel = "zlib-stream"
	case compress.ModeZstdStream:
		compLabel = "zstd-stream"
	}
	s.recordCompressMode(compLabel)

	enc, err := compress.NewStreamEncoder(compMode)
	if err != nil {
		log.Printf("replayer: encoder init failed: %v", err)
		return
	}
	defer enc.Close()

	connCtx, connCancel := context.WithCancel(r.Context())
	defer connCancel()

	var writeMu sync.Mutex
	sendRaw := func(jsonBytes []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wire, isBin, err := enc.Encode(jsonBytes)
		if err != nil {
			return err
		}
		_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		msgType := websocket.TextMessage
		if isBin {
			msgType = websocket.BinaryMessage
		}
		if err := conn.WriteMessage(msgType, wire); err != nil {
			return err
		}
		s.bytesSent.Add(uint64(len(wire)))
		return nil
	}

	helloBytes := []byte(fmt.Sprintf(`{"op":10,"d":{"heartbeat_interval":%d}}`, s.cfg.HeartbeatInterval.Milliseconds()))
	if err := sendRaw(helloBytes); err != nil {
		return
	}

	var lastHeartbeat atomic.Int64
	lastHeartbeat.Store(time.Now().UnixNano())

	go func() {
		timeout := s.cfg.HeartbeatInterval*2 + 5*time.Second
		ticker := time.NewTicker(s.cfg.HeartbeatInterval / 2)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				elapsed := time.Since(time.Unix(0, lastHeartbeat.Load()))
				if elapsed > timeout {
					s.zombieTimeouts.Add(1)
					log.Printf("replayer: zombie client timed out after %s without heartbeat", elapsed.Round(time.Second))
					writeMu.Lock()
					_ = conn.WriteControl(
						websocket.CloseMessage,
						websocket.FormatCloseMessage(4009, "Session timed out"),
						time.Now().Add(2*time.Second),
					)
					writeMu.Unlock()
					connCancel()
					_ = conn.Close()
					return
				}
			}
		}
	}()

	var (
		streamStarted bool
		streamCancel  context.CancelFunc
	)
	defer func() {
		if streamCancel != nil {
			streamCancel()
		}
	}()

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var cp clientPayload
		if err := json.Unmarshal(data, &cp); err != nil {
			continue
		}

		switch cp.Op {
		case 1: // HEARTBEAT
			lastHeartbeat.Store(time.Now().UnixNano())
			if err := sendRaw([]byte(`{"op":11,"d":null}`)); err != nil {
				return
			}

		case 2: // IDENTIFY
			if streamStarted {
				continue
			}
			var idp identifyPayload
			if err := json.Unmarshal(cp.D, &idp); err != nil {
				_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4002, "Decode error"), time.Now().Add(2*time.Second))
				return
			}
			if idp.Compress && compMode == compress.ModeNone {
				s.recordCompressMode("identify-compress-flag")
			}
			shardID := 0
			clientTotal := s.cfg.NumShards
			if len(idp.Shard) == 2 {
				shardID = idp.Shard[0]
				clientTotal = idp.Shard[1]
			}
			testReader, err := trace.OpenShardReader(s.cfg.TraceDir, shardID)
			if err != nil {
				log.Printf("replayer: invalid shard %d requested: %v", shardID, err)
				_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4010, "Invalid shard"), time.Now().Add(2*time.Second))
				return
			}
			_ = testReader.Close()

			sessID := fmt.Sprintf("mock-s%d-%d", shardID, s.sessSeq.Add(1))
			stCtx, stCancel := context.WithCancel(connCtx)
			sess := &sessionState{
				sessionID:       sessID,
				shardID:         shardID,
				clientNumShards: clientTotal,
				activeCancel:    stCancel,
			}
			s.sessionsMu.Lock()
			s.sessions[sessID] = sess
			s.sessionsMu.Unlock()

			s.identifiedTotal.Add(1)
			streamStarted = true
			streamCancel = stCancel
			go s.streamShard(stCtx, conn, &writeMu, sendRaw, sess, 0, 0, false)

		case 6: // RESUME
			if streamStarted {
				continue
			}
			var rp resumePayload
			if err := json.Unmarshal(cp.D, &rp); err != nil {
				_ = sendRaw([]byte(`{"op":9,"d":false}`))
				continue
			}
			s.sessionsMu.Lock()
			sess, ok := s.sessions[rp.SessionID]
			s.sessionsMu.Unlock()

			if !ok {
				s.invalidSessions.Add(1)
				_ = sendRaw([]byte(`{"op":9,"d":false}`))
				continue
			}

			sess.mu.Lock()
			prevLastSent := sess.lastSentSeq
			valid := rp.Seq <= prevLastSent
			oldCancel := sess.activeCancel
			stCtx, stCancel := context.WithCancel(connCtx)
			if valid {
				sess.activeCancel = stCancel
			}
			sess.mu.Unlock()

			if !valid {
				stCancel()
				s.invalidSessions.Add(1)
				_ = sendRaw([]byte(`{"op":9,"d":false}`))
				continue
			}
			if oldCancel != nil {
				oldCancel()
			}
			s.resumesTotal.Add(1)
			streamStarted = true
			streamCancel = stCancel
			go s.streamShard(stCtx, conn, &writeMu, sendRaw, sess, rp.Seq, prevLastSent, true)

		case 3, 4: // PRESENCE_UPDATE, VOICE_STATE_UPDATE
			// Accepted no-op.

		case 8: // REQUEST_GUILD_MEMBERS
			s.op8Requests.Add(1)
		}
	}
}

func (s *Server) streamShard(
	ctx context.Context,
	conn *websocket.Conn,
	writeMu *sync.Mutex,
	sendRaw func([]byte) error,
	sess *sessionState,
	resumeFromSeq uint32,
	prevLastSentSeq uint32,
	isResume bool,
) {
	reader, err := trace.OpenShardReader(s.cfg.TraceDir, sess.shardID)
	if err != nil {
		log.Printf("replayer: shard %d open trace error: %v", sess.shardID, err)
		return
	}
	defer reader.Close()

	var (
		buf                []byte
		resumedSent        = !isResume
		firstMs            uint64
		traceStartWall     time.Time
		seqOffset          uint32
		reconnectTriggered bool
		reconnectTimerC    <-chan time.Time
		reconnectTimer     *time.Timer
	)

	sess.mu.Lock()
	if isResume {
		firstMs = sess.firstRecordMs
		traceStartWall = sess.traceStartWall
		seqOffset = sess.seqOffset
		reconnectTriggered = sess.reconnectedOnce
	}
	sess.mu.Unlock()

	defer func() {
		if reconnectTimer != nil {
			reconnectTimer.Stop()
		}
	}()

	emitResumed := func(resumedSeq uint32) error {
		seqOffset++
		resumedJSON := []byte(fmt.Sprintf(`{"op":0,"t":"RESUMED","s":%d,"d":{}}`, resumedSeq))
		if err := sendRaw(resumedJSON); err != nil {
			return err
		}
		s.eventsSent.Add(1)
		sess.mu.Lock()
		sess.seqOffset = seqOffset
		sess.lastSentSeq = resumedSeq
		sess.mu.Unlock()
		resumedSent = true
		return nil
	}

	for {
		if ctx.Err() != nil {
			return
		}
		rec, err := reader.Next(buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if isResume && !resumedSent {
					nextSeq := resumeFromSeq + 1
					sess.mu.Lock()
					if sess.lastSentSeq >= nextSeq {
						nextSeq = sess.lastSentSeq + 1
					}
					sess.mu.Unlock()
					if err := emitResumed(nextSeq); err != nil {
						return
					}
				}
				sess.mu.Lock()
				if !sess.burstDone {
					sess.burstDone = true
					s.burstDoneShards.Add(1)
				}
				if !sess.finished {
					sess.finished = true
					s.finishedShards.Add(1)
				}
				sess.mu.Unlock()
				<-ctx.Done()
				return
			}
			log.Printf("replayer: shard %d read record error: %v", sess.shardID, err)
			return
		}
		buf = rec.Payload

		if !isResume && rec.Seq == 1 {
			firstMs = rec.TimestampMs
			traceStartWall = time.Now()
			sess.mu.Lock()
			sess.firstRecordMs = firstMs
			sess.traceStartWall = traceStartWall
			sess.mu.Unlock()

			if s.cfg.ReconnectAfter > 0 && sess.shardID < s.cfg.ReconnectCount && !reconnectTriggered {
				reconnectTimer = time.NewTimer(s.cfg.ReconnectAfter)
				reconnectTimerC = reconnectTimer.C
			}
		}

		outSeq := rec.Seq + seqOffset
		if isResume && outSeq <= resumeFromSeq {
			continue
		}

		var waitDur time.Duration
		if s.cfg.Speed > 0 {
			if s.cfg.BurstBoot && (rec.Phase == trace.PhaseReady || rec.Phase == trace.PhaseGuildBurst) {
				waitDur = 0
			} else if rec.TimestampMs > firstMs {
				delta := time.Duration(float64(rec.TimestampMs-firstMs)/s.cfg.Speed) * time.Millisecond
				target := traceStartWall.Add(delta)
				waitDur = time.Until(target)
			}
		}

		// Emit RESUMED after catch-up completes (either when entering future records or, in burst mode, once past prevLastSentSeq).
		if isResume && !resumedSent && (waitDur > 0 || (s.cfg.Speed == 0 && outSeq > prevLastSentSeq)) {
			if err := emitResumed(outSeq); err != nil {
				return
			}
			outSeq = rec.Seq + seqOffset
		}

		if rec.Phase == trace.PhaseSteady {
			sess.mu.Lock()
			if !sess.burstDone {
				sess.burstDone = true
				s.burstDoneShards.Add(1)
			}
			sess.mu.Unlock()
		}

		if waitDur > 0 {
			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-reconnectTimerC:
				timer.Stop()
				sess.mu.Lock()
				sess.reconnectedOnce = true
				sess.mu.Unlock()
				log.Printf("replayer: injecting deterministic OP 7 RECONNECT on shard %d (lastSeq=%d)", sess.shardID, sess.lastSentSeq)
				_ = sendRaw([]byte(`{"op":7,"d":null}`))
				writeMu.Lock()
				_ = conn.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(1012, "Service Restart"),
					time.Now().Add(2*time.Second),
				)
				writeMu.Unlock()
				_ = conn.Close()
				return
			case <-timer.C:
			}
		}

		select {
		case <-reconnectTimerC:
			sess.mu.Lock()
			sess.reconnectedOnce = true
			sess.mu.Unlock()
			log.Printf("replayer: injecting deterministic OP 7 RECONNECT on shard %d (lastSeq=%d)", sess.shardID, sess.lastSentSeq)
			_ = sendRaw([]byte(`{"op":7,"d":null}`))
			writeMu.Lock()
			_ = conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(1012, "Service Restart"),
				time.Now().Add(2*time.Second),
			)
			writeMu.Unlock()
			_ = conn.Close()
			return
		default:
		}

		payload := rec.Payload
		if rec.Phase == trace.PhaseReady {
			patched, err := patchReadyPayload(payload, sess.sessionID, s.cfg.PublicWSURL, sess.shardID, sess.clientNumShards, outSeq)
			if err == nil {
				payload = patched
			}
		} else if outSeq != rec.Seq {
			payload = patchSequence(payload, outSeq)
		}

		if err := sendRaw(payload); err != nil {
			return
		}
		s.eventsSent.Add(1)

		sess.mu.Lock()
		sess.lastSentSeq = outSeq
		if rec.Phase == trace.PhaseSteady && !sess.burstDone {
			sess.burstDone = true
			s.burstDoneShards.Add(1)
		}
		sess.mu.Unlock()
	}
}

func patchReadyPayload(raw []byte, sessionID, resumeURL string, shardID, totalShards int, seq uint32) ([]byte, error) {
	var env struct {
		Op int                        `json:"op"`
		T  string                     `json:"t"`
		S  uint32                     `json:"s"`
		D  map[string]json.RawMessage `json:"d"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	env.S = seq
	env.D["session_id"], _ = json.Marshal(sessionID)
	env.D["resume_gateway_url"], _ = json.Marshal(resumeURL)
	env.D["shard"], _ = json.Marshal([2]int{shardID, totalShards})
	return json.Marshal(env)
}

func patchSequence(raw []byte, newSeq uint32) []byte {
	dIdx := bytes.Index(raw, []byte(`,"d":`))
	if dIdx < 0 {
		return raw
	}
	sIdx := bytes.Index(raw[:dIdx], []byte(`,"s":`))
	if sIdx < 0 {
		return raw
	}
	var out bytes.Buffer
	out.Grow(len(raw) + 8)
	out.Write(raw[:sIdx+5])
	fmt.Fprintf(&out, "%d", newSeq)
	out.Write(raw[dIdx:])
	return out.Bytes()
}
