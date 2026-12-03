// Command slackmock runs the Slack mock as a process, for the local dev
// stacks: kōjō's chat.slack.api_url points at http://<listen>/api/, and the
// mock delivers mentions, DMs and button clicks to kōjō when its control API
// (/mock/...) is called.
//
//	slackmock -listen :8090 -kojo-url http://kojo:8080 -signing-secret dev-secret
//
//	curl -X POST localhost:8090/mock/mention -d '{"channel":"C1","user":"U1","text":"fix the build"}'
//	curl localhost:8090/mock/messages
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
	"strings"
	"syscall"
	"time"

	"github.com/xavidop/kojo/test/slackmock"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "slackmock:", err)
		os.Exit(1)
	}
}

// userFlags collects the repeated -user flag.
type userFlags []slackmock.User

func (u *userFlags) String() string { return fmt.Sprint(len(*u), " users") }

// Set parses "ID,name,email".
func (u *userFlags) Set(v string) error {
	parts := strings.Split(v, ",")
	if len(parts) != 3 || strings.TrimSpace(parts[0]) == "" {
		return errors.New("want ID,name,email")
	}
	name := strings.TrimSpace(parts[1])
	*u = append(*u, slackmock.User{
		ID:       strings.TrimSpace(parts[0]),
		Name:     strings.ToLower(strings.ReplaceAll(name, " ", ".")),
		RealName: name,
		Email:    strings.TrimSpace(parts[2]),
	})
	return nil
}

func run(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, args)
}

// serve runs the mock until ctx ends.
func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("slackmock", flag.ContinueOnError)
	var users userFlags
	listen := fs.String("listen", envOr("SLACKMOCK_LISTEN", ":8090"), "address to listen on (env SLACKMOCK_LISTEN)")
	kojoURL := fs.String("kojo-url", envOr("SLACKMOCK_KOJO_URL", "http://localhost:8080"),
		"base URL of kōjō, where events and clicks are delivered in http mode (env SLACKMOCK_KOJO_URL)")
	secret := fs.String("signing-secret", envOr("SLACKMOCK_SIGNING_SECRET", ""),
		"signing secret the deliveries are signed with; kōjō's chat.slack.signing_secret (env SLACKMOCK_SIGNING_SECRET)")
	botToken := fs.String("bot-token", envOr("SLACKMOCK_BOT_TOKEN", ""),
		"the only bot token the Web API accepts; any token when empty (env SLACKMOCK_BOT_TOKEN)")
	appToken := fs.String("app-token", envOr("SLACKMOCK_APP_TOKEN", ""),
		"the only app-level token Socket Mode accepts; any xapp- token when empty (env SLACKMOCK_APP_TOKEN)")
	fs.Var(&users, "user", "a workspace user as ID,name,email; repeatable")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if *secret == "" {
		// Fine when kōjō runs in socket mode, where nothing is signed.
		log.Warn("slackmock: no -signing-secret: kōjō in http mode will reject every delivery")
	}
	mock := slackmock.New(slackmock.Options{
		SigningSecret: *secret,
		KojoURL:       *kojoURL,
		BotToken:      *botToken,
		AppToken:      *appToken,
		Users:         users,
		Logger:        log,
	})
	defer mock.Close()

	srv := &http.Server{Handler: mock, ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	log.Info("slackmock: listening", "addr", ln.Addr().String(), "kojo_url", *kojoURL)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mock.Close()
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
