package relay

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
)

// Main is the relay program: it parses args with the standard flag package and serves
// plain HTTP and WebSocket on -listen until interrupted. TLS terminates in front of it
// (RELAY-CONFIG).
func Main(args []string, _, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.RelayBinary, flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "", "`address` to serve on, for example :8080 (required)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *listen == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+brand.RelayBinary+" -listen address")
		return 2
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Error("relay: listen", "err", err)
		return 1
	}
	srv := &http.Server{Handler: New(Config{Logger: log}), ReadHeaderTimeout: liveness}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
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
