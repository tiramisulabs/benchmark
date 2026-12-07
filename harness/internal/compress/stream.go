package compress

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zlib"
	"github.com/klauspost/compress/zstd"
)

var ZlibSuffix = []byte{0x00, 0x00, 0xff, 0xff}

// ZlibStreamDecoder decodes Discord transport-compressed (zlib-stream) JSON
// messages over a single WebSocket connection.
//
// Discord flushes each message with Z_SYNC_FLUSH (ending in 0x00 0x00 0xFF 0xFF),
// keeping a continuous deflate dictionary across messages. Because Go's flate
// reader would see EOF if backed directly by a bytes.Buffer, we feed complete
// flushed messages into a blocking channel reader and pull one JSON object per
// flushed message via json.Decoder.
type ZlibStreamDecoder struct {
	chunks  chan []byte
	results chan decodeResult
	pending bytes.Buffer
	closed  bool
}

type decodeResult struct {
	msg json.RawMessage
	err error
}

type chanReader struct {
	ch  <-chan []byte
	cur []byte
}

func (r *chanReader) Read(p []byte) (int, error) {
	for len(r.cur) == 0 {
		b, ok := <-r.ch
		if !ok {
			return 0, io.EOF
		}
		r.cur = b
	}
	n := copy(p, r.cur)
	r.cur = r.cur[n:]
	return n, nil
}

func NewZlibStreamDecoder() *ZlibStreamDecoder {
	d := &ZlibStreamDecoder{
		chunks:  make(chan []byte, 4),
		results: make(chan decodeResult, 4),
	}
	go d.loop()
	return d
}

func (d *ZlibStreamDecoder) loop() {
	defer close(d.results)
	cr := &chanReader{ch: d.chunks}
	zr, err := zlib.NewReader(cr)
	if err != nil {
		if !errors.Is(err, io.EOF) {
			d.results <- decodeResult{err: fmt.Errorf("zlib init: %w", err)}
		}
		return
	}
	defer zr.Close()

	dec := json.NewDecoder(zr)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			d.results <- decodeResult{err: fmt.Errorf("zlib json decode: %w", err)}
			return
		}
		d.results <- decodeResult{msg: raw}
	}
}

// Feed appends a WebSocket binary frame. When the frame completes a Z_SYNC_FLUSH
// message (ends with 00 00 ff ff), it returns the decompressed JSON bytes and ok=true.
// If the message spans multiple WebSocket frames, returns (nil, false, nil) until final frame.
func (d *ZlibStreamDecoder) Feed(frame []byte) ([]byte, bool, error) {
	if d.closed {
		return nil, false, errors.New("decoder closed")
	}
	d.pending.Write(frame)
	b := d.pending.Bytes()
	if len(b) < 4 || !bytes.Equal(b[len(b)-4:], ZlibSuffix) {
		return nil, false, nil
	}
	chunk := make([]byte, len(b))
	copy(chunk, b)
	d.pending.Reset()

	d.chunks <- chunk
	res, ok := <-d.results
	if !ok {
		return nil, false, io.EOF
	}
	if res.err != nil {
		return nil, false, res.err
	}
	return []byte(res.msg), true, nil
}

func (d *ZlibStreamDecoder) Close() {
	if !d.closed {
		d.closed = true
		close(d.chunks)
		for range d.results {
		}
	}
}

// Mode represents a Discord Gateway transport compression mode.
type Mode int

const (
	ModeNone Mode = iota
	ModeZlibStream
	ModeZstdStream
)

func ParseMode(compressParam string) Mode {
	switch compressParam {
	case "zlib-stream":
		return ModeZlibStream
	case "zstd-stream":
		return ModeZstdStream
	default:
		return ModeNone
	}
}

// StreamEncoder encodes Discord Gateway messages for a single WebSocket connection
// according to the negotiated transport compression mode.
type StreamEncoder struct {
	mode Mode
	buf  bytes.Buffer
	zw   *zlib.Writer
	zsw  *zstd.Encoder
}

func NewStreamEncoder(mode Mode) (*StreamEncoder, error) {
	e := &StreamEncoder{mode: mode}
	switch mode {
	case ModeZlibStream:
		zw, err := zlib.NewWriterLevel(&e.buf, zlib.BestSpeed)
		if err != nil {
			return nil, err
		}
		e.zw = zw
	case ModeZstdStream:
		zsw, err := zstd.NewWriter(&e.buf, zstd.WithEncoderLevel(zstd.SpeedFastest))
		if err != nil {
			return nil, err
		}
		e.zsw = zsw
	}
	return e, nil
}

func (e *StreamEncoder) Mode() Mode { return e.mode }

// Encode compresses msg (or returns msg verbatim if ModeNone).
// The returned slice is owned by the encoder and valid until the next Encode call.
func (e *StreamEncoder) Encode(msg []byte) ([]byte, bool, error) {
	switch e.mode {
	case ModeNone:
		return msg, false, nil
	case ModeZlibStream:
		e.buf.Reset()
		if _, err := e.zw.Write(msg); err != nil {
			return nil, true, err
		}
		if err := e.zw.Flush(); err != nil {
			return nil, true, err
		}
		return e.buf.Bytes(), true, nil
	case ModeZstdStream:
		e.buf.Reset()
		if _, err := e.zsw.Write(msg); err != nil {
			return nil, true, err
		}
		if err := e.zsw.Flush(); err != nil {
			return nil, true, err
		}
		return e.buf.Bytes(), true, nil
	default:
		return msg, false, nil
	}
}

func (e *StreamEncoder) Close() error {
	if e.zw != nil {
		return e.zw.Close()
	}
	if e.zsw != nil {
		return e.zsw.Close()
	}
	return nil
}
