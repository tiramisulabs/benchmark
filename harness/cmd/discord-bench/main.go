package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"discord-bench/internal/recorder"
	"discord-bench/internal/replayer"
	"discord-bench/internal/tlsutil"
	"discord-bench/internal/trace"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "record":
		err = runRecord(args)
	case "replay":
		err = runReplay(args)
	case "inspect":
		err = runInspect(args)
	case "gen-cert":
		err = runGenCert(args)
	default:
		usage()
		os.Exit(1)
	}
	if err != nil {
		log.Fatalf("error: %v", err)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `Usage: discord-bench <command> [flags]

Commands:
  record    Record live Discord Gateway traffic into a per-shard binary trace
  replay    Serve Mock Discord REST + Gateway v10 WebSocket from a recorded trace
  inspect   Inspect a recorded trace directory and print summary statistics
  gen-cert  Generate a local CA + TLS cert for discord.com and gateway.discord.gg
`)
}

func runRecord(args []string) error {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	tokenFile := fs.String("token-file", "", "Path to file containing Discord bot token (or use DISCORD_TOKEN env)")
	outDir := fs.String("out", "./traces/latest", "Output directory for recorded trace")
	numShards := fs.Int("shards", 0, "Total shard count (0 = use /gateway/bot recommendation)")
	onlyShards := fs.String("only-shards", "", "Comma-separated subset of shard IDs to record (e.g. 0 or 0,1,2)")
	maxConc := fs.Int("max-concurrency", 0, "Identify max_concurrency (0 = use /gateway/bot)")
	intents := fs.Int("intents", recorder.DefaultIntents, "Gateway intents bitmask")
	duration := fs.Duration("duration", 10*time.Minute, "Steady-state recording duration AFTER all shards finish guild burst")
	identifyGap := fs.Duration("identify-gap", 5500*time.Millisecond, "Minimum gap between IDENTIFY calls per bucket")
	burstIdle := fs.Duration("burst-idle", 30*time.Second, "Idle time after last initial GUILD_CREATE to mark burst done")
	noCompress := fs.Bool("no-compress", false, "Disable zlib-stream transport compression")
	_ = fs.Parse(args)

	token := os.Getenv("DISCORD_TOKEN")
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return fmt.Errorf("read token file: %w", err)
		}
		token = strings.TrimSpace(string(b))
	}
	if token == "" {
		return fmt.Errorf("provide --token-file or DISCORD_TOKEN")
	}

	var shardIDs []int
	if *onlyShards != "" {
		for _, part := range strings.Split(*onlyShards, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := strconv.Atoi(part)
			if err != nil {
				return fmt.Errorf("invalid shard id %q: %w", part, err)
			}
			shardIDs = append(shardIDs, id)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	meta, err := recorder.Run(ctx, recorder.Config{
		Token:          token,
		OutDir:         *outDir,
		NumShards:      *numShards,
		ShardIDs:       shardIDs,
		MaxConcurrency: *maxConc,
		Intents:        *intents,
		SteadyDuration: *duration,
		IdentifyGap:    *identifyGap,
		BurstIdleLimit: *burstIdle,
		NoCompress:     *noCompress,
	})
	if err != nil {
		return err
	}

	var totalEv, totalBytes uint64
	for _, st := range meta.ShardStats {
		totalEv += st.Events
		totalBytes += st.Bytes
	}
	log.Printf("recorder: finished cleanly | shards=%d events=%d size=%.2fMB out=%s",
		len(meta.RecordedShards), totalEv, float64(totalBytes)/(1024*1024), *outDir)
	return nil
}

func runReplay(args []string) error {
	fs := flag.NewFlagSet("replay", flag.ExitOnError)
	traceDir := fs.String("trace", "./traces/latest", "Recorded trace directory")
	listen := fs.String("listen", "127.0.0.1:8080", "HTTP/WS listen address (empty to disable)")
	tlsListen := fs.String("tls-listen", "", "HTTPS/WSS listen address (e.g. 127.0.0.1:443)")
	certPath := fs.String("cert", "./certs/server.crt", "TLS server certificate path")
	keyPath := fs.String("key", "./certs/server.key", "TLS server private key path")
	publicWS := fs.String("public-ws-url", "", "Public WS URL returned by /gateway/bot & READY")
	numShards := fs.Int("shards", 0, "Shard count to advertise in /gateway/bot (0 = trace default)")
	maxConc := fs.Int("max-concurrency", 0, "max_concurrency to advertise (0 = trace default)")
	hbInterval := fs.Duration("heartbeat-interval", 41250*time.Millisecond, "Gateway HELLO heartbeat_interval")
	speed := fs.Float64("speed", 1.0, "Replay speed multiplier (1.0 = realtime, 0 = max burst)")
	burstBoot := fs.Bool("burst-boot", false, "Send READY + initial GUILD_CREATE burst at max speed")
	reconnectAfter := fs.Duration("reconnect-after", 0, "Inject OP 7 RECONNECT after duration from shard READY (0 = disabled)")
	reconnectCount := fs.Int("reconnect-count", 0, "Number of shards (0..N-1) to inject OP 7 RECONNECT on")
	_ = fs.Parse(args)

	srv, err := replayer.New(replayer.Config{
		TraceDir:          *traceDir,
		ListenAddr:        *listen,
		TLSListenAddr:     *tlsListen,
		TLSCertPath:       *certPath,
		TLSKeyPath:        *keyPath,
		PublicWSURL:       *publicWS,
		NumShards:         *numShards,
		MaxConcurrency:    *maxConc,
		HeartbeatInterval: *hbInterval,
		Speed:             *speed,
		BurstBoot:         *burstBoot,
		ReconnectAfter:    *reconnectAfter,
		ReconnectCount:    *reconnectCount,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return srv.Run(ctx)
}

func runInspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	traceDir := fs.String("trace", "./traces/latest", "Trace directory to inspect")
	countEvents := fs.Bool("events", false, "Scan shard files and print event-type breakdown")
	_ = fs.Parse(args)

	meta, err := trace.ReadMeta(*traceDir)
	if err != nil {
		return err
	}
	var totalEv, totalBytes uint64
	var totalGuildsExpected, totalGuildsRecv, totalResumes, totalReids int
	for _, st := range meta.ShardStats {
		totalEv += st.Events
		totalBytes += st.Bytes
		totalGuildsExpected += st.GuildsExpected
		totalGuildsRecv += st.GuildsReceived
		totalResumes += st.Resumes
		totalReids += st.Reidentifies
	}

	fmt.Printf("Trace: %s\n", *traceDir)
	fmt.Printf("  RecordedAt:      %s\n", meta.RecordedAt)
	fmt.Printf("  Shards:          %d recorded (of %d total), max_concurrency=%d\n", len(meta.RecordedShards), meta.NumShards, meta.MaxConcurrency)
	fmt.Printf("  Intents:         %d\n", meta.Intents)
	fmt.Printf("  SteadyWindow:    start=%dms end=%dms (target=%dms)\n", meta.SteadyStartMs, meta.SteadyEndMs, meta.SteadyDurationMs)
	fmt.Printf("  Events:          %d (%.2f MB uncompressed)\n", totalEv, float64(totalBytes)/(1024*1024))
	fmt.Printf("  Guilds (boot):   %d received / %d expected\n", totalGuildsRecv, totalGuildsExpected)
	fmt.Printf("  Resumes/ReIDs:   %d resumes, %d re-identifies\n", totalResumes, totalReids)

	if *countEvents {
		byType := make(map[string]uint64)
		var buf []byte
		for _, id := range meta.RecordedShards {
			r, err := trace.OpenShardReader(*traceDir, id)
			if err != nil {
				return err
			}
			for {
				rec, err := r.Next(buf)
				if err == io.EOF {
					break
				}
				if err != nil {
					_ = r.Close()
					return err
				}
				buf = rec.Payload
				var env struct {
					T string `json:"t"`
				}
				_ = json.Unmarshal(rec.Payload, &env)
				byType[env.T]++
			}
			_ = r.Close()
		}
		type kv struct {
			k string
			v uint64
		}
		var list []kv
		for k, v := range byType {
			list = append(list, kv{k, v})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].v > list[j].v })
		fmt.Println("  Top event types:")
		for i, item := range list {
			if i >= 20 {
				break
			}
			fmt.Printf("    %-30s %d\n", item.k, item.v)
		}
	}
	return nil
}

func runGenCert(args []string) error {
	fs := flag.NewFlagSet("gen-cert", flag.ExitOnError)
	outDir := fs.String("out", "./certs", "Output directory for CA and TLS cert")
	_ = fs.Parse(args)

	ca, cert, key, err := tlsutil.GenerateLocalCerts(*outDir)
	if err != nil {
		return err
	}
	fmt.Printf("Generated local TLS certs:\n  CA:   %s\n  Cert: %s\n  Key:  %s\n", ca, cert, key)
	return nil
}
