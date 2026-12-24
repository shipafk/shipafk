package relay

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
)

const gigabyte = 1_000_000_000

// Main is the relay program: it parses args with the standard flag package and serves
// plain HTTP and WebSocket on -listen until interrupted. TLS terminates in front of it
// (RELAY-CONFIG).
func Main(args []string, _, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.RelayBinary, flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "", "`address` to serve on, for example :8080 (required)")
	freeGB := fs.Int("free-gb", brand.SelfHostRelayFreeGBMonth, "relayed `GB` per server and month (both directions, 1 GB is 10^9 bytes) before throttling; 0 never throttles")
	kbps := fs.Int("throttle-kbps", brand.SelfHostRelayThrottleKbps, "`kbit/s` shared by all pipes of a server over its free GB; 0 never throttles")
	ipHeader := fs.String("client-ip-header", "", "trusted proxy `header` carrying the client address; empty uses the socket address and ignores every header")
	controlURL := fs.String("control-url", "", "https `URL` of the control plane to report usage to; needs the "+envRelayToken+" environment variable")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *listen == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+brand.RelayBinary+" -listen address [-free-gb GB] [-throttle-kbps kbit/s] [-client-ip-header header] [-control-url URL]")
		return 2
	}
	if *freeGB < 0 || *freeGB > math.MaxInt64/gigabyte || *kbps < 0 {
		fmt.Fprintln(stderr, brand.RelayBinary+": -free-gb and -throttle-kbps must not be negative, and -free-gb must fit in 63 bits of bytes")
		return 2
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	reporter, err := reportingFor(*controlURL, os.Getenv(envRelayToken), clock.Real{}, log)
	if err != nil {
		fmt.Fprintln(stderr, brand.RelayBinary+": "+err.Error())
		return 2
	}
	limits := Limits{
		AllowanceBytes: int64(*freeGB) * gigabyte,
		ThrottleKbps:   *kbps,
		ClientIPHeader: *ipHeader,
	}
	if reporter != nil {
		limits.Usage, limits.Allowance = reporter, reporter.Allowance
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Error("relay: listen", "err", err)
		return 1
	}
	srv := &http.Server{Handler: New(Config{Logger: log, Limits: limits}), ReadHeaderTimeout: liveness}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if reporter != nil {
		reported := make(chan struct{})
		go func() {
			defer close(reported)
			reporter.Run(ctx)
		}()
		defer func() { stop(); <-reported }()
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	log.Info("relay: listening", "addr", ln.Addr().String())

	select {
	case err := <-served:
		log.Error("relay: serve", "err", err)
		return 1
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx) // hijacked WebSockets end with the process
	return 0
}
