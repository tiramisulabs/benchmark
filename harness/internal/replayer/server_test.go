package replayer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"discord-bench/internal/compress"
	"discord-bench/internal/trace"
	"github.com/gorilla/websocket"
)

func buildTestTrace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	w, err := trace.NewShardWriter(dir, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	records := []struct {
		ts    uint64
		phase uint8
		seq   uint32
		body  string
	}{
		{100, trace.PhaseReady, 1, `{"op":0,"t":"READY","s":1,"d":{"v":10,"session_id":"orig","resume_gateway_url":"wss://orig","shard":[0,2],"guilds":[{"id":"g1","unavailable":true}]}}`},
		{120, trace.PhaseGuildBurst, 2, `{"op":0,"t":"GUILD_CREATE","s":2,"d":{"id":"g1","name":"Test Guild"}}`},
		{150, trace.PhaseSteady, 3, `{"op":0,"t":"MESSAGE_CREATE","s":3,"d":{"id":"m1","content":"one"}}`},
		{350, trace.PhaseSteady, 4, `{"op":0,"t":"MESSAGE_CREATE","s":4,"d":{"id":"m2","content":"two"}}`},
		{500, trace.PhaseSteady, 5, `{"op":0,"t":"MESSAGE_CREATE","s":5,"d":{"id":"m3","content":"three"}}`},
	}
	for _, r := range records {
		if err := w.WriteRecord(r.ts, r.phase, r.seq, []byte(r.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	meta := &trace.Meta{
		RecordedAt:     time.Now().UTC().Format(time.RFC3339),
		NumShards:      2,
		RecordedShards: []int{0},
		MaxConcurrency: 16,
		Intents:        1,
		UserMe:         json.RawMessage(`{"id":"123","username":"CactusFire","bot":true}`),
		ApplicationMe:  json.RawMessage(`{"id":"123","name":"CactusFire"}`),
		ShardStats:     map[int]*trace.ShardStats{0: {ShardID: 0, Events: 5}},
	}
	if err := trace.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReplayIdentifyZlibAndResume(t *testing.T) {
	dir := buildTestTrace(t)
	srv, err := New(Config{
		TraceDir:          dir,
		PublicWSURL:       "ws://127.0.0.1:9999",
		NumShards:         1,
		MaxConcurrency:    16,
		HeartbeatInterval: 2 * time.Second,
		Speed:             1.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Check REST endpoints (/v10 and /v9).
	resp, err := http.Get(ts.URL + "/api/v10/gateway/bot")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("gateway/bot failed: %v %v", resp, err)
	}
	var gw map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&gw)
	resp.Body.Close()
	if gw["url"] != "ws://127.0.0.1:9999" || int(gw["shards"].(float64)) != 1 {
		t.Fatalf("unexpected gateway/bot response: %+v", gw)
	}

	// 2. Connect via WS with compress=zlib-stream and IDENTIFY.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/?v=10&encoding=json&compress=zlib-stream"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	dec := compress.NewZlibStreamDecoder()

	readMsg := func(c *websocket.Conn, d *compress.ZlibStreamDecoder) map[string]any {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		for {
			mt, data, err := c.ReadMessage()
			if err != nil {
				t.Fatalf("read ws: %v", err)
			}
			var raw []byte
			if mt == websocket.BinaryMessage && d != nil {
				var ok bool
				raw, ok, err = d.Feed(data)
				if err != nil {
					t.Fatalf("zlib feed: %v", err)
				}
				if !ok {
					continue
				}
			} else {
				raw = data
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("json: %v", err)
			}
			return m
		}
	}

	hello := readMsg(conn, dec)
	if int(hello["op"].(float64)) != 10 {
		t.Fatalf("expected OP 10 HELLO, got %v", hello)
	}

	// Send HEARTBEAT and verify OP 11 ACK.
	_ = conn.WriteJSON(map[string]any{"op": 1, "d": nil})
	ack := readMsg(conn, dec)
	if int(ack["op"].(float64)) != 11 {
		t.Fatalf("expected OP 11 ACK, got %v", ack)
	}

	// Send IDENTIFY.
	_ = conn.WriteJSON(map[string]any{
		"op": 2,
		"d":  map[string]any{"token": "mock", "intents": 1, "shard": []int{0, 1}},
	})

	// Receive READY (seq 1), GUILD_CREATE (seq 2), MESSAGE_CREATE (seq 3).
	ready := readMsg(conn, dec)
	if ready["t"] != "READY" {
		t.Fatalf("expected READY, got %v", ready)
	}
	rd := ready["d"].(map[string]any)
	sessID := rd["session_id"].(string)
	if !strings.HasPrefix(sessID, "mock-s0-") || rd["resume_gateway_url"] != "ws://127.0.0.1:9999" {
		t.Fatalf("READY not patched properly: %v", rd)
	}

	gc := readMsg(conn, dec)
	if gc["t"] != "GUILD_CREATE" || int(gc["s"].(float64)) != 2 {
		t.Fatalf("expected GUILD_CREATE s=2, got %v", gc)
	}
	m1 := readMsg(conn, dec)
	if m1["t"] != "MESSAGE_CREATE" || int(m1["s"].(float64)) != 3 {
		t.Fatalf("expected MESSAGE_CREATE s=3, got %v", m1)
	}

	// 3. Simulate abrupt disconnect right after s=3, then RESUME from seq=2 (missing s=3!).
	dec.Close()
	_ = conn.Close()

	conn2, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/?v=10&encoding=json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()

	hello2 := readMsg(conn2, nil)
	if int(hello2["op"].(float64)) != 10 {
		t.Fatalf("expected HELLO on reconnect")
	}
	_ = conn2.WriteJSON(map[string]any{
		"op": 6,
		"d":  map[string]any{"token": "mock", "session_id": sessID, "seq": 2},
	})

	// Should replay s=3 (m1), then RESUMED (s=4), then m2 (s=5), then m3 (s=6)!
	var gotTypes []string
	var gotSeqs []int
	for i := 0; i < 4; i++ {
		ev := readMsg(conn2, nil)
		gotTypes = append(gotTypes, ev["t"].(string))
		gotSeqs = append(gotSeqs, int(ev["s"].(float64)))
	}
	wantTypes := []string{"MESSAGE_CREATE", "RESUMED", "MESSAGE_CREATE", "MESSAGE_CREATE"}
	for i := range wantTypes {
		if gotTypes[i] != wantTypes[i] {
			t.Fatalf("resume event %d type got %v want %v (all=%v seqs=%v)", i, gotTypes[i], wantTypes[i], gotTypes, gotSeqs)
		}
		if i > 0 && gotSeqs[i] != gotSeqs[i-1]+1 {
			t.Fatalf("non-monotonic sequences after resume: %v", gotSeqs)
		}
	}

	// 4. Verify invalid RESUME returns OP 9 (d:false).
	conn3, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/?v=10&encoding=json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn3.Close()
	_ = readMsg(conn3, nil) // HELLO
	_ = conn3.WriteJSON(map[string]any{
		"op": 6,
		"d":  map[string]any{"token": "mock", "session_id": "nonexistent", "seq": 1},
	})
	inv := readMsg(conn3, nil)
	if int(inv["op"].(float64)) != 9 || inv["d"].(bool) != false {
		t.Fatalf("expected OP 9 d=false, got %v", inv)
	}
}
