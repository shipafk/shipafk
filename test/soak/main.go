//go:build soak

// Command soak is the F-03 AC2 relay soak tool (never in the gate). It starts the relay
// binary given by -relay as a child process on a loopback port, raises RLIMIT_NOFILE (Unix;
// see rlimit_windows.go for Windows), opens -pipes idle pipes through it from one in-process
// daemon identity, holds them for -minutes (or -duration, not both; 10 minutes when neither
// is given) and reports the RELAY PROCESS's peak memory, not its own:
//
//	soak -relay <binary built from cmd/relay> [-pipes 5000] [-minutes 10]
//
// It ends with one line holding pipes=<opened> drops=<dropped> relay_rss_bytes=<peak RSS
// of the relay process> per_pipe_bytes=<relay RSS / pipes>, and exits 0 only when every
// pipe opened, none dropped before the time ended and the peak is under 400 MB; a peak that
// could not be read fails too. Each pipe announces a distinct client address in a trusted
// header (-client-ip-header of the relay), so the 20-attempts-a-minute limit per server and
// address does not refuse the soak itself.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

const (
	ipHeader = "X-Soak-Client"
	opening  = 8           // pipes opened at once, under the relay's 16 waiting clients per server
	rssLimit = 400_000_000 // the relay's peak memory must stay under this (F-03 AC2)
)

func main() {
	relayBin := flag.String("relay", "", "relay `binary` built from cmd/relay (required)")
	pipes := flag.Int("pipes", 5000, "idle `pipes` to open")
	hold := flag.Duration("duration", 10*time.Minute, "how long to hold the pipes open; not with -minutes")
	minutes := flag.Int("minutes", 0, "whole `minutes` to hold the pipes open; not with -duration")
	flag.Parse()
	given := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if given["minutes"] {
		if given["duration"] || *minutes <= 0 {
			flag.Usage()
			os.Exit(2)
		}
		*hold = time.Duration(*minutes) * time.Minute
	}
	if *relayBin == "" || *pipes < 1 || *hold <= 0 || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*relayBin, *pipes, *hold); err != nil {
		fmt.Fprintln(os.Stderr, "soak:", err)
		os.Exit(1)
	}
}

func run(relayBin string, pipes int, hold time.Duration) error {
	limit, err := raiseNoFile()
	if err != nil {
		return fmt.Errorf("raise RLIMIT_NOFILE: %w", err)
	}
	if need := uint64(2*pipes + 64); limit != 0 && limit < need {
		return fmt.Errorf("RLIMIT_NOFILE is %d, %d pipes need about %d", limit, pipes, need)
	}
	// The whole run is bounded so the tool always reaps its relay before a caller's timeout.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, hold+time.Minute+time.Duration(pipes)*10*time.Millisecond)
	defer cancel()

	relay, base, err := startRelay(ctx, relayBin)
	if err != nil {
		return err
	}
	reaped := false
	var rss uint64
	reap := func() {
		if !reaped {
			reaped, rss = true, stopAndMeasure(relay)
		}
	}
	defer reap()

	srv, err := identity.Generate()
	if err != nil {
		return err
	}
	var stopping atomic.Bool
	var drops atomic.Int64
	daemon, err := relayclient.New(relayclient.Config{URL: base, Identity: srv, Logger: slog.New(slog.DiscardHandler),
		Serve: func(ctx context.Context, sock *conn.Socket) error { <-ctx.Done(); return nil }})
	if err != nil {
		return err
	}
	dctx, dcancel := context.WithCancel(ctx)
	ddone := make(chan struct{})
	go func() { _ = daemon.Run(dctx); close(ddone) }()
	defer func() { dcancel(); <-ddone }()

	pipeURL := base + "/v1/client/" + srv.ID()
	var readers sync.WaitGroup
	pctx, pcancel := context.WithCancel(ctx)
	defer func() { pcancel(); readers.Wait() }()
	keep := func(ws *websocket.Conn) {
		readers.Add(1)
		go func() {
			defer readers.Done()
			defer ws.CloseNow()
			if _, _, err := ws.Read(pctx); err != nil && !stopping.Load() {
				drops.Add(1)
			}
		}()
	}

	// The first pipe waits for the daemon's control socket to come up.
	first, err := firstPipe(ctx, pipeURL)
	if err != nil {
		return err
	}
	keep(first)
	var opened atomic.Int64
	opened.Add(1)
	start := time.Now()
	var openErr error
	var once sync.Once
	next := make(chan int)
	var openers sync.WaitGroup
	for range opening {
		openers.Add(1)
		go func() {
			defer openers.Done()
			for i := range next {
				ws, err := openPipe(ctx, pipeURL, i)
				if err != nil {
					once.Do(func() { openErr = fmt.Errorf("pipe %d: %w", i, err) })
					continue
				}
				opened.Add(1)
				keep(ws)
			}
		}()
	}
	for i := 1; i < pipes && ctx.Err() == nil; i++ {
		next <- i
	}
	close(next)
	openers.Wait()
	fmt.Printf("opened %d of %d pipes in %v\n", opened.Load(), pipes, time.Since(start).Round(time.Millisecond))

	if openErr == nil {
		select {
		case <-time.After(hold):
		case <-ctx.Done():
			openErr = errors.New("interrupted or out of time before the duration ended")
		}
	}
	stopping.Store(true)
	reap()
	n := opened.Load()
	fmt.Printf("pipes=%d drops=%d relay_rss_bytes=%d per_pipe_bytes=%d\n", n, drops.Load(), rss, rss/uint64(max(n, 1)))
	switch {
	case openErr != nil:
	case n != int64(pipes) || drops.Load() != 0:
		openErr = fmt.Errorf("%d of %d pipes opened, %d dropped", n, pipes, drops.Load())
	}
	return errors.Join(openErr, memoryVerdict(rss))
}

// memoryVerdict judges the relay's peak memory: unread is a failure, never a pass.
func memoryVerdict(rss uint64) error {
	switch {
	case rss == 0:
		return errors.New("the relay's memory could not be read")
	case rss >= rssLimit:
		return fmt.Errorf("relay peak memory %d bytes, MISSED: it must be under %d, over by %d bytes (%.1f%%)",
			rss, rssLimit, rss-rssLimit, 100*float64(rss-rssLimit)/rssLimit)
	}
	return nil
}

// startRelay runs the relay on a free loopback port and waits for /healthz. Its output is
// discarded: it logs one line per pipe.
func startRelay(ctx context.Context, bin string) (*exec.Cmd, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	cmd := exec.Command(bin, "-listen", addr, "-client-ip-header", ipHeader)
	if err := cmd.Start(); err != nil {
		return nil, "", fmt.Errorf("start relay: %w", err)
	}
	for ctx.Err() == nil {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return cmd, "ws://" + addr, nil
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	stopAndMeasure(cmd)
	return nil, "", errors.New("relay /healthz never answered")
}

// firstPipe retries pipe 0 until the daemon's control socket is up (the relay answers 4404
// before that), for at most 10 s.
func firstPipe(ctx context.Context, u string) (*websocket.Conn, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		ws, err := openPipe(ctx, u, 0)
		if err == nil || time.Now().After(deadline) || ctx.Err() != nil {
			return ws, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// openPipe dials the relay as client i (a distinct 10.0.0.0/8 address) and waits for the
// status messages waiting and connected (PROTOCOL 10.2).
func openPipe(ctx context.Context, u string, i int) (*websocket.Conn, error) {
	octx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ip := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
	ws, _, err := websocket.Dial(octx, u, &websocket.DialOptions{HTTPHeader: http.Header{ipHeader: {ip.String()}}})
	if err != nil {
		return nil, err
	}
	for _, want := range []string{"waiting", "connected"} {
		_, msg, err := ws.Read(octx)
		var st struct {
			Status string `json:"status"`
		}
		if err == nil && (json.Unmarshal(msg, &st) != nil || st.Status != want) {
			err = fmt.Errorf("relay status %q, want %q", st.Status, want)
		}
		if err != nil {
			_ = ws.CloseNow()
			return nil, err
		}
	}
	return ws, nil
}
