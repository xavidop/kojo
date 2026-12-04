// Command sentrymock serves the fake Sentry API of package sentrymock: the
// alerts.sentry.base_url of the development stacks (make dev-sbx, make
// dev-kind).
//
//	sentrymock -listen :8092 -org test-org -token <the token kōjō sends>
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/xavidop/kojo/test/sentrymock"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "sentrymock:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, args)
}

// serve runs the mock until ctx ends.
func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sentrymock", flag.ContinueOnError)
	listen := fs.String("listen", envOr("SENTRYMOCK_LISTEN", ":8092"), "address to listen on (env SENTRYMOCK_LISTEN)")
	org := fs.String("org", envOr("SENTRYMOCK_ORG", "test-org"), "the organization slug the API answers for; kōjō's alerts.sentry.org (env SENTRYMOCK_ORG)")
	token := fs.String("token", envOr("SENTRYMOCK_TOKEN", ""),
		"the only bearer token the API accepts; kōjō's alerts.sentry.token; any token when empty (env SENTRYMOCK_TOKEN)")
	prefix := fs.String("short-id-prefix", envOr("SENTRYMOCK_SHORT_ID_PREFIX", sentrymock.DefaultShortIDPrefix),
		"what starts every issue's short ID (env SENTRYMOCK_SHORT_ID_PREFIX)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *org == "" {
		return errors.New("-org is empty")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	mock := sentrymock.New(sentrymock.Options{Org: *org, Token: *token, ShortIDPrefix: *prefix, Logger: log})

	srv := &http.Server{Handler: mock, ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	log.Info("sentrymock: listening", "addr", ln.Addr().String(), "org", *org)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
