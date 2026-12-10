package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/dashboard"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/mcp"
	"github.com/xavidop/kojo/internal/version"
	"github.com/xavidop/kojo/schemas"
)

// maxWebhook bounds a webhook delivery's body.
const maxWebhook = 25 << 20

// The webhook and chat routes take requests from anyone, and read a body of
// up to maxWebhook before its signature can be checked. These bound what an
// unsigned sender can hold: the time to send a body (the server has no
// ReadTimeout, which would also cut MCP and the API short), and how many
// deliveries are read and handled at once. Variables so tests can shorten
// them.
var (
	inboundReadTimeout = 30 * time.Second
	maxInbound         = 64
)

// MetricsHandler serves the Prometheus registry. It runs on
// server.metrics_listen, never on the main port.
func (a *App) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(a.Registry, promhttp.HandlerOpts{}))
	return mux
}

// Handler builds the HTTP handler of the server: health, webhooks, chat
// routes, MCP, and the dashboard with its API. Metrics are on a port of
// their own (MetricsHandler).
func (a *App) Handler(ctx context.Context) (http.Handler, error) {
	// The engine's resolver, which doctor uses too: sessions, doctor and
	// the dashboard share one set of logins and caches.
	var logins *mcplogin.Resolver
	if a.Engine != nil {
		logins = a.Engine.Logins
	}
	dash, err := dashboard.New(ctx, dashboard.Deps{
		Boot: a.Boot, Store: a.Store, Config: a.Config, Skills: a.Skills, Engine: a.Engine, Models: a.Models, Forges: a.Forges,
		Eval: a.Eval, History: a.Eval, Schemas: schemas.All(), Log: a.Log, Version: version.Version,
		Doctor: func(ctx context.Context, skipProbe bool) any { return a.Doctor(ctx, skipProbe) },
		Logins: logins,
	})
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		cctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := a.Store.Ping(cctx); err != nil {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	// Answered here so a scraper still pointed at the main port gets a clear
	// 404 instead of the dashboard's page.
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "metrics are served on server.metrics_listen, not on this port", http.StatusNotFound)
	})
	slots := make(chan struct{}, maxInbound)
	for name, f := range a.Forges {
		mux.Handle("POST /webhooks/"+name, inbound(slots, a.webhook(f)))
	}
	for name, t := range a.Trackers {
		mux.Handle("POST /webhooks/"+name, inbound(slots, a.trackerWebhook(t)))
	}
	for name, src := range a.Alerts {
		mux.Handle("POST /webhooks/"+name, inbound(slots, a.alertWebhook(src)))
	}
	for _, ad := range a.Chats {
		for path, h := range ad.Routes(a.Engine) {
			mux.Handle(path, inbound(slots, h))
		}
	}
	mux.Handle("/mcp", mcp.Handler(dash.Handler(), version.Version))
	mux.Handle("/", dash.Handler())
	return mux, nil
}

// inbound guards a route that takes deliveries from outside. The body must
// arrive within inboundReadTimeout; and when maxInbound deliveries are
// already being read or handled, the request is answered 503 with
// Retry-After at once, and the connection is closed. The deadline is set
// first, so even a refused request's body, which the server may read to
// reuse the connection, cannot hold it longer. It is lifted once the whole
// body has been read: a handler still at work after it would otherwise see
// its request's context cancelled. A body that failed, cut off or too
// large, keeps it, so what is left of it is not waited for either.
func inbound(slots chan struct{}, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(inboundReadTimeout)); err == nil {
			r.Body = &deadlineBody{ReadCloser: r.Body, lift: func() { _ = rc.SetReadDeadline(time.Time{}) }}
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "5")
			w.Header().Set("Connection", "close")
			http.Error(w, "too many deliveries at once, try again", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// deadlineBody lifts the read deadline when the body has been read to its
// end.
type deadlineBody struct {
	io.ReadCloser
	lift   func()
	lifted bool
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) && !b.lifted {
		b.lifted = true
		b.lift()
	}
	return n, err
}

// webhook receives a forge's deliveries. The forge verifies the signature;
// the engine decides whether the event becomes work. An event kōjō ignores
// is still a successful delivery, so the forge does not retry or disable
// the hook.
func (a *App) webhook(f forge.Forge) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhook))
		if err != nil {
			http.Error(w, "body too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}
		ev, err := f.ParseWebhook(r, body)
		answer := func(status int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": msg})
		}
		switch {
		case errors.Is(err, forge.ErrBadSignature):
			a.Log.Warn("webhook with a bad signature", "forge", f.Name(), "remote", r.RemoteAddr)
			answer(http.StatusUnauthorized, "signature does not verify")
			return
		case errors.Is(err, forge.ErrIgnored):
			answer(http.StatusAccepted, "ignored")
			return
		case err != nil:
			a.Log.Error("webhook", "forge", f.Name(), "err", err)
			answer(http.StatusBadRequest, "could not read the event")
			return
		}
		// The delivery is acknowledged whatever happens next, so the work is
		// detached from the request.
		err = a.Engine.HandleForgeEvent(context.WithoutCancel(r.Context()), f, ev)
		switch {
		case errors.Is(err, core.ErrRejected):
			answer(http.StatusAccepted, err.Error())
		case err != nil:
			a.Log.Error("webhook", "forge", f.Name(), "kind", ev.Kind, "repo", ev.Repo.String(), "err", err)
			answer(http.StatusInternalServerError, "could not handle the event")
		default:
			answer(http.StatusAccepted, "accepted")
		}
	}
}

// setupTracing exports traces over OTLP/HTTP when an endpoint is configured.
// Genkit and the core both use the global tracer provider, so model calls,
// subagents and sessions land in one trace.
func (a *App) setupTracing(ctx context.Context) (func(context.Context) error, error) {
	var opts []otlptracehttp.Option
	if ep := a.Boot.Telemetry.OTLPEndpoint; ep != "" {
		// Like OTEL_EXPORTER_OTLP_ENDPOINT: a base URL gets the standard
		// traces path; a URL that already has a path is used as written.
		if u, err := url.Parse(ep); err == nil && (u.Path == "" || u.Path == "/") {
			ep = strings.TrimSuffix(ep, "/") + "/v1/traces"
		}
		opts = append(opts, otlptracehttp.WithEndpointURL(ep))
	} else if !otlpEnv() {
		return func(context.Context) error { return nil }, nil
	}
	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}
	res, err := resource.Merge(resource.Default(), resource.NewWithAttributes(semconv.SchemaURL,
		semconv.ServiceName(a.Boot.Telemetry.ServiceName), semconv.ServiceVersion(version.Version)))
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

// resealTimeout bounds one pass of resealLogins. Each row is one short
// transaction (read and hold the row, open, seal, write), a few
// milliseconds on a healthy database, so ten minutes leaves room for some
// 100,000 rows at 6 ms each, far more logins than an install keeps. A pass
// that a stalled database holds past it gives way: the rows it did not
// reach stay under their previous key, which still opens them, and the
// next start goes on.
var resealTimeout = 10 * time.Minute

// resealLogins seals again under secrets.key's current key every stored
// login of an MCP server that a previous key sealed
// (mcplogin.Resolver.Reseal), once per start, beside the rest of the start.
// Every kōjō server runs it, and none waits for another: each row is
// compared while it is held before it is written, so two servers at once
// still seal each row once, and the pass holds one database connection at
// a time, as any query does. Without a key it does nothing. It never stops
// the start: a row left under a previous key still opens while that key is
// listed in secrets.previous_keys. Each pass logs how many rows it sealed
// again: at Info when it ends or the server's shutdown cuts it, at Warn
// when resealTimeout cuts it, at Error, with fixed words, when it fails.
func (a *App) resealLogins(ctx context.Context) error {
	if a.Engine == nil || !a.Engine.Logins.HasKey() {
		return nil
	}
	pass, cancel := context.WithTimeout(ctx, resealTimeout)
	defer cancel()
	n, err := a.Engine.Logins.Reseal(pass)
	switch {
	case err == nil:
		a.Log.Info("mcp logins: logins of MCP servers sealed again under the current key", "sealed_again", n)
	case ctx.Err() != nil:
		a.Log.Info("mcp logins: sealing the logins of MCP servers again under the current key stopped with the server; the next start goes on",
			"sealed_again", n)
	case pass.Err() != nil:
		a.Log.Warn("mcp logins: sealing the logins of MCP servers again under the current key took longer than its bound and stopped; the next start goes on",
			"sealed_again", n, "bound", resealTimeout)
	default:
		a.Log.Error("mcp logins: some logins of MCP servers could not be sealed again under the current key, and stay under their key", "sealed_again", n)
	}
	return nil
}

// Serve runs everything until ctx ends: the HTTP server, the workers, the
// scheduler, the config watcher, the chat connections, the embedded proxy
// or the re-sending of a remote proxy's policies, and the sandbox reaper.
// It returns the first failure of any of them.
func (a *App) Serve(ctx context.Context) error {
	shutdownTracing, err := a.setupTracing(ctx)
	if err != nil {
		return err
	}
	handler, err := a.Handler(ctx)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", a.Boot.Server.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", a.Boot.Server.Listen, err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	var msrv *http.Server
	var mln net.Listener
	if addr := a.Boot.Server.MetricsListen; addr != "off" && addr != "" {
		if mln, err = net.Listen("tcp", addr); err != nil {
			_ = ln.Close()
			return fmt.Errorf("listen on %s (server.metrics_listen): %w", addr, err)
		}
		msrv = &http.Server{Handler: a.MetricsHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	run := func(name string, fn func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(ctx); err != nil && ctx.Err() == nil {
				cancel(fmt.Errorf("%s: %w", name, err))
			}
		}()
	}
	run("http", func(context.Context) error {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	if msrv != nil {
		run("metrics", func(context.Context) error {
			if err := msrv.Serve(mln); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
	}
	run("config watcher", a.Config.Run)
	run("workers", a.Engine.Run)
	run("scheduler", a.Engine.RunScheduler)
	run("campaigns", a.Engine.RunCampaigns)
	run("reaper", a.Engine.RunReaper)
	run("secrets", a.resealLogins)
	if a.Proxy != nil {
		run("proxy", a.Proxy.Run)
	}
	if a.ProxyClient != nil {
		run("proxy policies", a.ProxyClient.Run)
	}
	for name, ad := range a.Chats {
		run("chat "+name, func(ctx context.Context) error { return ad.Run(ctx, a.Engine) })
	}
	// A repository's skill index follows config changes (a skill activated
	// in the dashboard changes what its repositories resolve to).
	a.Config.Subscribe(func(c store.ConfigChange) { a.Engine.Wake() })

	a.Log.Info("kōjō is serving", "listen", a.Boot.Server.Listen, "metrics_listen", a.Boot.Server.MetricsListen, "public_url", a.Boot.Server.PublicURL,
		"driver", a.Boot.Sandbox.Driver, "models", a.Models.Mode(), "version", version.Version)
	<-ctx.Done()

	// Stop accepting requests; sessions in flight checkpoint and are
	// released for another replica (or the next start) to resume.
	sctx, scancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer scancel()
	_ = srv.Shutdown(sctx)
	if msrv != nil {
		_ = msrv.Shutdown(sctx)
	}
	// Alerts answered before the listener closed are still being queued.
	if !a.StopAlerts(sctx) {
		a.Log.Warn("stopped with alerts still being handled: their sources send them again the next time their rules or monitors fire")
	}
	wg.Wait()
	_ = shutdownTracing(sctx)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return nil
}
