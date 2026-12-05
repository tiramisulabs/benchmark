package compress

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestZlibStreamRoundtripAndSplitFrames(t *testing.T) {
	enc, err := NewStreamEncoder(ModeZlibStream)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()

	dec := NewZlibStreamDecoder()
	defer dec.Close()

	msgs := []string{
		`{"op":10,"d":{"heartbeat_interval":41250}}`,
		`{"op":0,"t":"READY","s":1,"d":{"session_id":"abc","guilds":[{"id":"1","unavailable":true}]}}`,
		`{"op":0,"t":"GUILD_CREATE","s":2,"d":{"id":"1","name":"` + strings.Repeat("big-guild-", 5000) + `"}}`,
		`{"op":0,"t":"MESSAGE_CREATE","s":3,"d":{"id":"999","content":"hello world"}}`,
	}

	for i, want := range msgs {
		wire, isBin, err := enc.Encode([]byte(want))
		if err != nil {
			t.Fatalf("msg %d encode: %v", i, err)
		}
		if !isBin {
			t.Fatalf("msg %d expected binary", i)
		}
		if !bytes.HasSuffix(wire, ZlibSuffix) {
			t.Fatalf("msg %d missing zlib sync flush suffix", i)
		}

		// Copy wire because encoder reuses internal buffer.
		cp := append([]byte(nil), wire...)

		// Simulate multi-frame split for the large message.
		if i == 2 && len(cp) > 32 {
			half := len(cp) / 2
			got, ok, err := dec.Feed(cp[:half])
			if err != nil || ok || got != nil {
				t.Fatalf("partial frame should wait, got ok=%v err=%v", ok, err)
			}
			cp = cp[half:]
		}

		got, ok, err := dec.Feed(cp)
		if err != nil {
			t.Fatalf("msg %d decode: %v", i, err)
		}
		if !ok {
			t.Fatalf("msg %d expected complete message", i)
		}
		if !json.Valid(got) || string(got) != want {
			t.Fatalf("msg %d mismatch:\ngot:  %s\nwant: %s", i, string(got), want)
		}
	}
}

func TestZstdStreamEncode(t *testing.T) {
	enc, err := NewStreamEncoder(ModeZstdStream)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()

	var full bytes.Buffer
	msgs := []string{
		`{"op":10,"d":{"heartbeat_interval":41250}}`,
		`{"op":0,"t":"MESSAGE_CREATE","s":1,"d":{"content":"hi"}}`,
	}
	for _, m := range msgs {
		w, isBin, err := enc.Encode([]byte(m))
		if err != nil || !isBin {
			t.Fatalf("zstd encode failed: %v", err)
		}
		full.Write(w)
	}
	zr, err := zstd.NewReader(&full)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	dec := json.NewDecoder(zr)
	for i, want := range msgs {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			t.Fatalf("zstd decode %d: %v", i, err)
		}
		if string(raw) != want {
			t.Fatalf("zstd mismatch %d: got %s want %s", i, string(raw), want)
		}
	}
}
