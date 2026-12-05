package trace

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	Magic   = "DGB1"
	Version = uint32(1)

	PhaseReady      uint8 = 0
	PhaseGuildBurst uint8 = 1
	PhaseSteady     uint8 = 2

	fileHeaderSize   = 16
	recordHeaderSize = 17
)

type Meta struct {
	RecordedAt       string              `json:"recorded_at"`
	NumShards        int                 `json:"num_shards"`
	RecordedShards   []int               `json:"recorded_shards"`
	MaxConcurrency   int                 `json:"max_concurrency"`
	Intents          int                 `json:"intents"`
	SteadyDurationMs int64               `json:"steady_duration_ms"`
	SteadyStartMs    int64               `json:"steady_start_ms"`
	SteadyEndMs      int64               `json:"steady_end_ms"`
	GatewayBot       json.RawMessage     `json:"gateway_bot"`
	UserMe           json.RawMessage     `json:"user_me"`
	ApplicationMe    json.RawMessage     `json:"application_me"`
	ShardStats       map[int]*ShardStats `json:"shard_stats"`
}

type ShardStats struct {
	ShardID         int    `json:"shard_id"`
	Events          uint64 `json:"events"`
	Bytes           uint64 `json:"bytes"`
	ReadyMs         int64  `json:"ready_ms"`
	GuildsExpected  int    `json:"guilds_expected"`
	GuildsReceived  int    `json:"guilds_received"`
	GuildBurstEndMs int64  `json:"guild_burst_end_ms"`
	LastEventMs     int64  `json:"last_event_ms"`
	Resumes         int    `json:"resumes"`
	Reidentifies    int    `json:"reidentifies"`
}

type Record struct {
	TimestampMs uint64
	Phase       uint8
	Seq         uint32
	Payload     []byte
}

func ShardPath(dir string, shardID int) string {
	return filepath.Join(dir, "shards", fmt.Sprintf("shard-%03d.bin", shardID))
}

func MetaPath(dir string) string {
	return filepath.Join(dir, "meta.json")
}

func WriteMeta(dir string, meta *Meta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := MetaPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, MetaPath(dir))
}

func ReadMeta(dir string) (*Meta, error) {
	data, err := os.ReadFile(MetaPath(dir))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

type ShardWriter struct {
	path        string
	shardID     uint32
	totalShards uint32
	f           *os.File
	bw          *bufio.Writer
	hdrBuf      [recordHeaderSize]byte
}

func NewShardWriter(dir string, shardID, totalShards int) (*ShardWriter, error) {
	if err := os.MkdirAll(filepath.Join(dir, "shards"), 0o755); err != nil {
		return nil, err
	}
	w := &ShardWriter{
		path:        ShardPath(dir, shardID),
		shardID:     uint32(shardID),
		totalShards: uint32(totalShards),
	}
	if err := w.Reset(); err != nil {
		return nil, err
	}
	return w, nil
}

// Reset truncates the shard trace file and writes a fresh header.
// Used when a shard receives OP 9 (non-resumable) and must re-IDENTIFY cleanly.
func (w *ShardWriter) Reset() error {
	if w.bw != nil {
		_ = w.bw.Flush()
	}
	if w.f != nil {
		_ = w.f.Close()
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 256*1024)
	var hdr [fileHeaderSize]byte
	copy(hdr[0:4], Magic)
	binary.LittleEndian.PutUint32(hdr[4:8], Version)
	binary.LittleEndian.PutUint32(hdr[8:12], w.shardID)
	binary.LittleEndian.PutUint32(hdr[12:16], w.totalShards)
	if _, err := bw.Write(hdr[:]); err != nil {
		_ = f.Close()
		return err
	}
	w.f = f
	w.bw = bw
	return nil
}

func (w *ShardWriter) WriteRecord(tsMs uint64, phase uint8, seq uint32, payload []byte) error {
	binary.LittleEndian.PutUint64(w.hdrBuf[0:8], tsMs)
	w.hdrBuf[8] = phase
	binary.LittleEndian.PutUint32(w.hdrBuf[9:13], seq)
	binary.LittleEndian.PutUint32(w.hdrBuf[13:17], uint32(len(payload)))
	if _, err := w.bw.Write(w.hdrBuf[:]); err != nil {
		return err
	}
	_, err := w.bw.Write(payload)
	return err
}

func (w *ShardWriter) Flush() error {
	if w.bw == nil {
		return nil
	}
	return w.bw.Flush()
}

func (w *ShardWriter) Close() error {
	var firstErr error
	if w.bw != nil {
		if err := w.bw.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		w.bw = nil
	}
	if w.f != nil {
		if err := w.f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		w.f = nil
	}
	return firstErr
}

type ShardReader struct {
	ShardID     uint32
	TotalShards uint32
	f           *os.File
	br          *bufio.Reader
	hdrBuf      [recordHeaderSize]byte
}

func OpenShardReader(dir string, shardID int) (*ShardReader, error) {
	f, err := os.Open(ShardPath(dir, shardID))
	if err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(f, 256*1024)
	var hdr [fileHeaderSize]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("read header: %w", err)
	}
	if string(hdr[0:4]) != Magic {
		_ = f.Close()
		return nil, fmt.Errorf("invalid trace magic %q", string(hdr[0:4]))
	}
	ver := binary.LittleEndian.Uint32(hdr[4:8])
	if ver != Version {
		_ = f.Close()
		return nil, fmt.Errorf("unsupported trace version %d", ver)
	}
	return &ShardReader{
		ShardID:     binary.LittleEndian.Uint32(hdr[8:12]),
		TotalShards: binary.LittleEndian.Uint32(hdr[12:16]),
		f:           f,
		br:          br,
	}, nil
}

// Next reads the next record. It reuses dst if provided and large enough.
// Returns io.EOF at end of stream.
func (r *ShardReader) Next(dst []byte) (Record, error) {
	_, err := io.ReadFull(r.br, r.hdrBuf[:])
	if err != nil {
		if errors.Is(err, io.EOF) {
			return Record{}, io.EOF
		}
		return Record{}, err
	}
	tsMs := binary.LittleEndian.Uint64(r.hdrBuf[0:8])
	phase := r.hdrBuf[8]
	seq := binary.LittleEndian.Uint32(r.hdrBuf[9:13])
	length := binary.LittleEndian.Uint32(r.hdrBuf[13:17])

	var payload []byte
	if cap(dst) >= int(length) {
		payload = dst[:length]
	} else {
		payload = make([]byte, length)
	}
	if _, err := io.ReadFull(r.br, payload); err != nil {
		return Record{}, err
	}
	return Record{
		TimestampMs: tsMs,
		Phase:       phase,
		Seq:         seq,
		Payload:     payload,
	}, nil
}

func (r *ShardReader) Close() error {
	if r.f != nil {
		err := r.f.Close()
		r.f = nil
		return err
	}
	return nil
}
