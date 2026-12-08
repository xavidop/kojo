// Package app assembles kōjō from its deployment config: the store, the
// day-2 config manager, the model gateway, the sandbox driver and its proxy,
// the surfaces, the engine and the HTTP server. The CLI's commands are thin
// wrappers around it.
package app

import (
	"context"
	"crypto/x509"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/xavidop/kojo/evals"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/report"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/docker"
	"github.com/xavidop/kojo/internal/sandbox/e2b"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/sandbox/k8s"
	"github.com/xavidop/kojo/internal/sandbox/sbx"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/store/postgres"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/bitbucket"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/discord"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forgejo"
	"github.com/xavidop/kojo/internal/surfaces/github"
	"github.com/xavidop/kojo/internal/surfaces/gitlab"
	"github.com/xavidop/kojo/internal/surfaces/mattermost"
	"github.com/xavidop/kojo/internal/surfaces/slack"
	"github.com/xavidop/kojo/internal/surfaces/teams"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
	"github.com/xavidop/kojo/internal/version"
	builtin "github.com/xavidop/kojo/skills"
)

// DefaultImage is the sandbox image of kits that name none, unless
// sandbox.image overrides it: the toolchain image published with each
// release (deploy/toolchain).
func DefaultImage() string {
	tag := strings.TrimPrefix(version.Version, "v")
	if tag == "" || tag == "dev" || strings.Contains(tag, "-") {
		tag = "latest"
	}
	return "ghcr.io/xavidop/kojo-toolchain:" + tag
}

// Options change how Build assembles the app.
type Options struct {
	Logger *slog.Logger
	// MemoryStore uses the in-memory store instead of Postgres: `kojo eval
	// --local` and tests. Nothing is persisted.
	MemoryStore bool
	// Migrate applies pending migrations while building (kojo serve).
	Migrate bool
	// NoSurfaces skips the forges and chat adapters (kojo eval --local).
	NoSurfaces bool
	// NoSeed leaves an empty database's day-2 config unwritten (kojo
	// doctor, which only inspects).
	NoSeed bool
	// Fixtures replaces the built-in eval fixtures (kojo eval --local
	// --factory: a repository's own laid over them). Nil means the built-in
	// ones.
	Fixtures fs.FS
}

// App is a built kōjō.
type App struct {
	Boot     *config.Boot
	Log      *slog.Logger
	Store    store.Store
	Config   *config.Manager
	Skills   *skills.Resolver
	Models   models.Gateway
	Driver   sandbox.Driver
	Proxy    *proxy.Server // nil when the proxy is remote or unused
	Forges   map[string]forge.Forge
	Chats    map[string]chat.Adapter
	Trackers map[string]tracker.Tracker
	Engine   *core.Engine
	Eval     *eval.Runner
	Registry *prometheus.Registry
	Image    string

	// ProxyClient drives a remote proxy; nil when it is embedded or unused.
	// Its Run sends sandbox policies again after the proxy restarts.
	ProxyClient *proxy.Client

	// Alerts are the sources of production alerts (alerts.go), by name.
	Alerts map[string]alerts.Source
	// alertSlots bounds the alerts handled at once; alertWork is what
	// StopAlerts waits for at shutdown, after alertsStopped (under
	// alertMu) ended the taking of new ones.
	alertOnce     sync.Once
	alertSlots    chan struct{}
	alertWork     sync.WaitGroup
	alertMu       sync.Mutex
	alertsStopped bool

	closers []func()
}

// Close releases what Build opened.
func (a *App) Close() {
	for i := len(a.closers) - 1; i >= 0; i-- {
		a.closers[i]()
	}
}

// Build assembles the app. It connects to the database but starts nothing:
// Serve does.
func Build(ctx context.Context, boot *config.Boot, o Options) (app *App, err error) {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	a := &App{Boot: boot, Log: log, Registry: prometheus.NewRegistry(), Forges: map[string]forge.Forge{}, Chats: map[string]chat.Adapter{},
		Trackers: map[string]tracker.Tracker{}, Alerts: map[string]alerts.Source{}}
	a.Registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	defer func() {
		if err != nil {
			a.Close()
		}
	}()

	// Store.
	if o.MemoryStore {
		a.Store = memory.New()
	} else {
		pg, err := postgres.Open(ctx, postgres.Options{URL: boot.Database.URL, MaxConns: boot.Database.MaxConns, Logger: log})
		if err != nil {
			return nil, err
		}
		a.Store = pg
		a.closers = append(a.closers, pg.Close)
		if o.Migrate {
			n, err := pg.Migrate(ctx)
			if err != nil {
				return nil, err
			}
			if n > 0 {
				log.Info("database migrated", "applied", n)
			}
		}
	}

	// Surfaces.
	var forgeHosts []string
	if !o.NoSurfaces {
		if forgeHosts, err = a.buildSurfaces(); err != nil {
			return nil, err
		}
	}

	// Day-2 config: loaded, and seeded from kojo.yaml on the first start.
	a.Config = config.NewManager(a.Store, log)
	if pending(ctx, a.Store) {
		// Without the schema there is nothing to load; doctor reports it.
		log.Warn("the database is not migrated: run kojo migrate")
	} else {
		if err := a.Config.Load(ctx); err != nil {
			return nil, err
		}
		if !o.NoSeed {
			if err := a.Config.Seed(ctx, boot, forgeHosts); err != nil {
				return nil, err
			}
		}
	}

	a.Skills, err = skills.NewResolver(builtin.FS, a.Config, func(name string) (skills.RepoReader, bool) {
		f, ok := a.Forges[name]
		return f, ok
	})
	if err != nil {
		return nil, err
	}

	a.Models, err = models.New(ctx, models.Options{Config: boot.Models, Logger: log})
	if err != nil {
		return nil, err
	}

	a.Image = boot.Sandbox.Image
	if a.Image == "" {
		a.Image = DefaultImage()
	}
	fixtures := o.Fixtures
	if fixtures == nil {
		fixtures = evals.FS
	}
	// The one resolver of named credentials, for the core and doctor. A
	// secrets.key that makes no keyring is a config error already. It
	// counts the refreshes of stored logins in the core's metrics.
	metrics := core.NewMetrics(a.Registry)
	ld, err := mcplogin.BootDeps(boot, a.Store, log)
	if err != nil {
		return nil, err
	}
	ld.OnRefresh = metrics.LoginRefresh
	logins := mcplogin.New(ld)
	a.Engine = &core.Engine{
		Store: a.Store, Config: a.Config, Skills: a.Skills, Models: a.Models, Forges: a.Forges, Chats: a.Chats, Trackers: a.Trackers, NamedCredentials: boot.Credentials,
		Logins:   logins,
		Fixtures: eval.Fixture(fixtures), FixtureForge: eval.FixtureForge(fixtures), FixtureMCP: eval.FixtureMCP(fixtures),
		MCPPrivateHosts: boot.MCP.PrivateHosts, Dev: boot.Dev,
		DefaultImage: a.Image, SandboxTTL: boot.Sandbox.TTL.D(),
		PublicURL: boot.Server.PublicURL, Workers: boot.Server.Workers, Log: log, Metrics: metrics,
	}
	// The drivers resolve credentials through the engine, which holds the
	// forge clients: nothing else ever sees a token.
	if err := a.buildDriver(); err != nil {
		return nil, err
	}
	a.Engine.Driver = a.Driver

	tiers := make([]string, 0, len(boot.Models.Tiers))
	for name, t := range boot.Models.Tiers {
		tiers = append(tiers, name+"="+t.Provider+"/"+t.Model)
	}
	slices.Sort(tiers) // the same text on every run
	a.Eval = &eval.Runner{Engine: a.Engine, Store: a.Store, FS: fixtures, Log: log, Models: strings.Join(tiers, " ")}
	// Self-improvement measures its proposals with the same evals.
	a.Engine.Evals = a.Eval
	// Pull request descriptions link a session's shareable report where
	// settings/reports allows; the dashboard serves it (internal/report).
	a.Engine.Reports = report.New(report.Options{Secret: boot.Server.Auth.SessionSecret, PublicURL: boot.Server.PublicURL,
		Store: a.Store, Config: a.Config, Public: core.PublicSession, ConfidentialSkill: a.Skills.BuiltinConfidential, Log: log})
	return a, nil
}

func pending(ctx context.Context, st store.Store) bool {
	m, ok := st.(doctor.Migrations)
	if !ok {
		return false
	}
	n, err := m.PendingMigrations(ctx)
	return err == nil && n > 0
}

// buildSurfaces creates the configured forges and chat adapters and returns
// the forges' hostnames, for the initial egress allowlist.
func (a *App) buildSurfaces() ([]string, error) {
	b := a.Boot
	var hosts []string
	host := func(raw, def string) {
		if raw == "" {
			raw = def
		}
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			hosts = append(hosts, sandbox.EgressHost(u))
		}
	}
	if c := b.Forges.GitHub; c != nil {
		f, err := github.New(*c, github.WithLogger(a.Log))
		if err != nil {
			return nil, fmt.Errorf("forges.github: %w", err)
		}
		a.Forges["github"] = f
		if c.BaseURL == "" {
			hosts = append(hosts, "github.com")
		} else {
			host(c.BaseURL, "")
		}
	}
	if c := b.Forges.GitLab; c != nil {
		f, err := gitlab.New(*c, gitlab.WithLogger(a.Log))
		if err != nil {
			return nil, fmt.Errorf("forges.gitlab: %w", err)
		}
		a.Forges["gitlab"] = f
		host(c.BaseURL, "https://gitlab.com")
	}
	if c := b.Forges.Forgejo; c != nil {
		f, err := forgejo.New(*c, forgejo.WithLogger(a.Log))
		if err != nil {
			return nil, fmt.Errorf("forges.forgejo: %w", err)
		}
		a.Forges["forgejo"] = f
		host(c.BaseURL, "")
	}
	if c := b.Forges.Bitbucket; c != nil {
		f, err := bitbucket.New(*c, bitbucket.WithLogger(a.Log))
		if err != nil {
			return nil, fmt.Errorf("forges.bitbucket: %w", err)
		}
		a.Forges[bitbucket.Name] = f
		hosts = append(hosts, "bitbucket.org", "api.bitbucket.org")
	}
	if c := b.Chat.Slack; c != nil {
		ad, err := slack.New(*c, slack.WithLogger(a.Log))
		if err != nil {
			return nil, fmt.Errorf("chat.slack: %w", err)
		}
		a.Chats[ad.Name()] = ad
	}
	if c := b.Chat.Discord; c != nil {
		ad, err := discord.New(*c, discord.WithLogger(a.Log))
		if err != nil {
			return nil, fmt.Errorf("chat.discord: %w", err)
		}
		a.Chats[ad.Name()] = ad
	}
	if c := b.Chat.Mattermost; c != nil {
		// The Mattermost server sends button clicks to the public URL.
		ad, err := mattermost.New(*c, b.Server.PublicURL, mattermost.WithLogger(a.Log))
		if err != nil {
			return nil, fmt.Errorf("chat.mattermost: %w", err)
		}
		a.Chats[ad.Name()] = ad
	}
	if c := b.Chat.Teams; c != nil {
		ad, err := teams.New(*c, teams.WithLogger(a.Log))
		if err != nil {
			return nil, fmt.Errorf("chat.teams: %w", err)
		}
		a.Chats[ad.Name()] = ad
	}
	// chat adapters: one block per surface, in the form of the Slack block
	// above (teams, discord, mattermost).
	if err := a.buildTrackers(); err != nil { // trackers.go
		return nil, err
	}
	if err := a.buildAlerts(); err != nil { // alerts.go
		return nil, err
	}
	return hosts, nil
}

// reapFunc adapts a driver's Reap to the engine's.
func reapFunc(r interface {
	Reap(context.Context) ([]string, error)
}, log *slog.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		ids, err := r.Reap(ctx)
		if len(ids) > 0 {
			log.Info("reaped expired sandboxes", "sandboxes", ids)
		}
		return err
	}
}

// buildDriver creates the sandbox driver and, for the drivers that use
// kojo-proxy, the proxy or the client of a remote one.
func (a *App) buildDriver() error {
	sb := a.Boot.Sandbox
	creds := a.Engine.Credentials()
	switch sb.Driver {
	case config.DriverFake:
		a.Driver = fake.New()
		return nil
	case config.DriverSBX:
		// Docker Sandboxes has its own host-side proxy and credential
		// injection: kojo-proxy is not involved.
		d, err := sbx.New(sbx.Options{Binary: sb.SBX.Binary, KitsDir: sb.SBX.KitsDir, Credentials: creds, Logger: a.Log,
			MaxResources: sb.MaxResources})
		if err != nil {
			return fmt.Errorf("sandbox.sbx: %w", err)
		}
		a.Driver, a.Engine.Reap = d, reapFunc(d, a.Log)
		return nil
	}

	ctl, err := a.buildProxy()
	if err != nil {
		return err
	}
	switch sb.Driver {
	case config.DriverDocker:
		d, err := docker.New(docker.Options{Binary: sb.Docker.Binary, Network: sb.Docker.Network, Proxy: ctl, Credentials: creds, Logger: a.Log,
			MaxResources: sb.MaxResources})
		if err != nil {
			return fmt.Errorf("sandbox.docker: %w", err)
		}
		a.Driver, a.Engine.Reap = d, reapFunc(d, a.Log)
	case config.DriverK8s:
		d, err := k8s.New(k8s.Options{Namespace: sb.K8s.Namespace, RuntimeClass: sb.K8s.RuntimeClass, WarmPoolSize: sb.K8s.WarmPoolSize,
			StorageClass: sb.K8s.StorageClass, Kubeconfig: sb.K8s.Kubeconfig, Proxy: ctl, Credentials: creds, Dev: a.Boot.Dev, Logger: a.Log,
			MaxResources: sb.MaxResources, UnschedulableTimeout: sb.K8s.UnschedulableTimeout.D()})
		if err != nil {
			return fmt.Errorf("sandbox.k8s: %w", err)
		}
		a.Driver, a.Engine.Reap = d, reapFunc(d, a.Log)
	case config.DriverE2B:
		// Outside dev mode the driver refuses a sandbox whose network the
		// service did not restrict to kojo-proxy.
		// The driver's default template is the image of kits that name none.
		d, err := e2b.New(e2b.Options{APIKey: sb.E2B.APIKey, APIURL: sb.E2B.APIURL, Domain: sb.E2B.Domain, SandboxURL: sb.E2B.SandboxURL,
			Template: a.Image, Proxy: ctl, Credentials: creds, AllowOpenEgress: a.Boot.Dev, Logger: a.Log})
		if err != nil {
			return fmt.Errorf("sandbox.e2b: %w", err)
		}
		a.Driver, a.Engine.Reap = d, reapFunc(d, a.Log)
	default:
		return fmt.Errorf("sandbox.driver %q is not available", sb.Driver)
	}
	return nil
}

// buildProxy returns the controller of kojo-proxy: the embedded server, or a
// client of the remote one.
func (a *App) buildProxy() (proxy.Controller, error) {
	p := a.Boot.Sandbox.Proxy
	if p.Mode == "remote" {
		c, err := proxy.NewClient(proxy.ClientOptions{URL: p.AdminURL, URLs: p.AdminURLs, DiscoverDNS: p.AdminDiscovery == "dns",
			Token: p.AdminToken, Logger: a.Log, Registerer: a.Registry})
		if err != nil {
			return nil, fmt.Errorf("sandbox.proxy: %w", err)
		}
		a.ProxyClient = c
		return c, nil
	}
	srv, err := NewProxy(a.Boot, a.Log, a.Registry, a.proxyAudit)
	if err != nil {
		return nil, err
	}
	a.Proxy = srv
	a.closers = append(a.closers, func() { _ = srv.Close() })
	return srv, nil
}

// NewProxy builds kojo-proxy from the deployment config. `kojo proxy` runs
// it standalone, with its admin API; `kojo serve` embeds it.
func NewProxy(boot *config.Boot, log *slog.Logger, reg prometheus.Registerer, onDecision func(proxy.Decision)) (*proxy.Server, error) {
	p := boot.Sandbox.Proxy
	ca, err := proxy.LoadOrCreateCA(p.CACertFile, p.CAKeyFile)
	if err != nil {
		return nil, fmt.Errorf("sandbox.proxy: %w", err)
	}
	opts := proxy.Options{Listen: p.Listen, AdvertiseURL: p.AdvertiseURL, CA: ca, Logger: log, Registerer: reg, OnDecision: onDecision,
		AllowPrivate: p.AllowPrivate, PrivateHosts: p.PrivateHosts,
		MaxConnsPerSandbox: p.MaxConnsPerSandbox, IdleTimeout: p.IdleTimeout.D()}
	if p.UpstreamCAFile != "" {
		pem, err := os.ReadFile(p.UpstreamCAFile)
		if err != nil {
			return nil, fmt.Errorf("sandbox.proxy.upstream_ca_file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("sandbox.proxy.upstream_ca_file: %s holds no PEM certificate", p.UpstreamCAFile)
		}
		opts.UpstreamRoots = pool
	}
	if p.Mode == "remote" {
		// Standalone: the core reaches it through the admin API.
		opts.AdminListen, opts.AdminToken = p.AdminListen, p.AdminToken
		// A replica takes no sandbox traffic (/readyz) until a kōjō server
		// has sent it the policies, or until the timeout.
		opts.SyncTimeout, opts.SyncSettle = p.SyncTimeout.D(), proxy.DefaultSyncSettle
	}
	srv, err := proxy.New(opts)
	if err != nil {
		return nil, fmt.Errorf("sandbox.proxy: %w", err)
	}
	return srv, nil
}

// proxyAudit writes refused egress attempts to the audit log: a sandbox
// reaching for a host outside its allowlist is worth a trace.
func (a *App) proxyAudit(d proxy.Decision) {
	if d.Allowed {
		return
	}
	go func() {
		if err := a.Store.AppendAudit(context.Background(), store.AuditEntry{Actor: "sandbox:" + d.SandboxID,
			Action: "proxy.deny", Target: d.Target()}); err != nil {
			a.Log.Warn("audit write failed", "action", "proxy.deny", "err", err)
		}
	}()
}

// Doctor runs the doctor checks against the built app.
func (a *App) Doctor(ctx context.Context, skipProbe bool) *doctor.Report {
	var replicas doctor.ProxyReplicas
	if a.ProxyClient != nil {
		replicas = a.ProxyClient
	}
	// A nil *skills.Resolver in the interface would not be nil.
	var resolver doctor.SkillResolver
	if a.Skills != nil {
		resolver = a.Skills
	}
	var logins *mcplogin.Resolver
	if a.Engine != nil {
		logins = a.Engine.Logins
	}
	return doctor.Run(ctx, doctor.Deps{Boot: a.Boot, Store: a.Store, Config: a.Config, Models: a.Models, Driver: a.Driver,
		Forges: a.Forges, Chats: a.Chats, Trackers: a.Trackers, Alerts: a.Alerts, Proxy: replicas, DefaultImage: a.Image, SkipProbe: skipProbe,
		Skills: resolver, Logins: logins})
}

// FixturesFS exposes the embedded eval fixtures.
func FixturesFS() fs.FS { return evals.FS }
