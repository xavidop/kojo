// Package doctor checks that a kōjō deployment is safe and complete: the
// database, the sandbox driver and its isolation, that egress is really
// blocked, the replicas of a remote kojo-proxy, the forges and their branch
// protection, chat, the model gateway,
// budgets, sign-in and the activation gate. `kojo doctor` prints its report
// and exits non-zero when a check fails.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// Statuses of a check.
const (
	OK   = "ok"
	Warn = "warn"
	Fail = "fail"
	Skip = "skip"
)

// Check is one result.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// Report is everything doctor found.
type Report struct {
	// OK is false when any check failed.
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

// Migrations is implemented by the Postgres store.
type Migrations interface {
	PendingMigrations(ctx context.Context) (int, error)
	HasVector() bool
}

// Pool is implemented by a store with a pool of connections (Postgres).
type Pool interface {
	// PoolSize is how many connections the pool holds at most.
	PoolSize() int
}

// minPool is the smallest pool doctor does not warn about. The store keeps
// one connection for the config watcher's LISTEN and one free, and lets the
// pool's size minus two holders (leads, campaign updates, MCP login updates)
// hold one each while they call the store: below 4 they take turns, and
// sessions share the free connection with the one at work.
const minPool = 4

// SkillResolver resolves the skills of a scope ("" for the org); the
// skills package's Resolver is one.
type SkillResolver interface {
	Resolve(ctx context.Context, repoID string, snap *config.Snapshot) (*skills.Set, error)
}

// Deps is what doctor inspects. Nil parts are reported as skipped.
type Deps struct {
	Boot   *config.Boot
	Store  store.Store
	Config *config.Manager
	Models models.Gateway
	Driver sandbox.Driver
	Forges map[string]forge.Forge
	Chats  map[string]chat.Adapter
	// Trackers are the issue trackers (trackers.go).
	Trackers map[string]tracker.Tracker
	// Alerts are the sources of production alerts (alerts.go).
	Alerts map[string]alerts.Source
	// Proxy is the client of a remote kojo-proxy; nil when the proxy is
	// embedded or not used.
	Proxy ProxyReplicas
	// DefaultImage is the image of the egress probe's sandbox.
	DefaultImage string
	// SkipProbe leaves out the checks that create a sandbox.
	SkipProbe bool
	// Skills resolves each scope's skills, for the limits check and the
	// check of skills an MCP server's list leaves out; nil leaves the names
	// of settings/limits skills unchecked and that check out.
	Skills SkillResolver
	// Logins resolves kojo.yaml's named credentials for whoever names them
	// (internal/mcplogin); nil is the resolver of Boot.
	Logins *mcplogin.Resolver
}

// logins is d.Logins, or the resolver of d.Boot and d.Store.
func (d Deps) logins() *mcplogin.Resolver {
	if d.Logins != nil {
		return d.Logins
	}
	return bootLogins(d.Boot, d.Store)
}

// bootLogins is the resolver of boot, for Deps without one and for the
// checks the dashboard calls with the boot configuration alone
// (CheckEngine, ListMCPTools). It logs where doctor's probes log
// (slog.Default). A secrets.key that makes no keyring, which the loader
// refuses, leaves it without keys: the credentials resolve all the same.
func bootLogins(boot *config.Boot, st store.Store) *mcplogin.Resolver {
	r, err := mcplogin.FromBoot(boot, st, slog.Default())
	if err != nil {
		noKey := *boot
		noKey.Secrets = config.Secrets{}
		r, _ = mcplogin.FromBoot(&noKey, st, slog.Default())
	}
	return r
}

// Run runs every check. It never stops at the first failure: the report is
// the whole picture.
func Run(ctx context.Context, d Deps) *Report {
	r := &Report{OK: true}
	add := func(name, status, format string, a ...any) {
		r.Checks = append(r.Checks, Check{Name: name, Status: status, Detail: fmt.Sprintf(format, a...)})
		if status == Fail {
			r.OK = false
		}
	}
	dev := d.Boot != nil && d.Boot.Dev

	// Mode.
	if dev {
		add("mode", Fail, "dev: true is set: insecure sandbox drivers and an unauthenticated dashboard are allowed. Remove it for production")
	} else {
		add("mode", OK, "production mode")
	}

	// Database.
	if d.Store == nil {
		add("database", Skip, "no database connection")
	} else {
		pingErr := d.Store.Ping(ctx)
		if pingErr != nil {
			add("database", Fail, "%v", pingErr)
		} else if m, ok := d.Store.(Migrations); ok {
			pending, err := m.PendingMigrations(ctx)
			switch {
			case err != nil:
				add("database", Fail, "reading the migration state: %v", err)
			case pending > 0:
				add("database", Fail, "%d migration(s) pending: run kojo migrate", pending)
			default:
				add("database", OK, "reachable, migrations applied")
			}
			if m.HasVector() {
				add("team memory", OK, "pgvector is available")
			} else {
				add("team memory", Warn, "pgvector is not installed: memory search uses full-text search only")
			}
		} else {
			add("database", Warn, "not Postgres: this store does not persist (tests and local evals only)")
		}
		if p, ok := d.Store.(Pool); ok && pingErr == nil {
			if n := p.PoolSize(); n < minPool {
				add("database pool", Warn, "the database pool holds %d connections: with fewer than %d, the scheduler, self-improvement, the curator, campaign updates and login refreshes run one at a time, and while one runs, sessions share one connection with it; set database.max_conns to %d or more",
					n, minPool, minPool)
			}
		}
	}

	// Sandbox driver and isolation.
	enforced := false
	if d.Driver == nil {
		add("sandbox driver", Skip, "no driver")
	} else {
		h, err := d.Driver.Health(ctx)
		switch {
		case err != nil:
			add("sandbox driver", Fail, "%s: %v", d.Driver.Name(), err)
		default:
			add("sandbox driver", OK, "%s %s — %s", d.Driver.Name(), h.Version, h.Detail)
			if h.Isolation.Secure() {
				add("sandbox isolation", OK, "%s", h.Isolation)
			} else {
				add("sandbox isolation", Fail, "%s does not isolate untrusted code from the host: use sbx, or k8s with Kata or gVisor", h.Isolation)
			}
			enforced = h.EgressEnforced
			if h.EgressEnforced {
				add("sandbox egress", OK, "sandboxes have no route out except the proxy")
			} else {
				add("sandbox egress", Fail, "the driver reports that sandboxes can bypass the proxy: the allowlist is not enforced")
			}
			if !h.Docker {
				add("sandbox docker", Warn, "sandboxes cannot run their own Docker daemon: skills that build images or start services run without it")
			}
		}
		if !d.SkipProbe && err == nil {
			status, detail := probeEgress(ctx, d.Driver, d.DefaultImage, enforced)
			add("egress probe", status, "%s", detail)
		}
	}
	if d.Proxy != nil {
		checkProxy(ctx, d.Proxy, add)
	}

	// Forges.
	if len(d.Forges) == 0 {
		add("forges", Warn, "no forge is configured: kōjō can only be driven from the CLI and chat, and cannot open pull requests")
	}
	for _, name := range sortedKeys(d.Forges) {
		if err := d.Forges[name].Check(ctx); err != nil {
			add("forge "+name, Fail, "%v", err)
		} else {
			add("forge "+name, OK, "reachable, permissions sufficient")
		}
	}

	// Branch protection on enabled repositories.
	if d.Config != nil {
		snap := d.Config.Snapshot("")
		var repos []string
		for id, e := range snap.Repos.Repos {
			if e.Enabled {
				repos = append(repos, id)
			}
		}
		sort.Strings(repos)
		if len(repos) == 0 {
			add("repositories", Warn, "no repository is enabled yet")
		}
		for _, id := range repos {
			repo, err := skills.ParseRepoID(id)
			f, ok := d.Forges[repo.Forge]
			if err != nil || !ok {
				add("branch protection "+id, Fail, "its forge is not configured")
				continue
			}
			info, err := f.GetRepo(ctx, repo)
			if err != nil {
				add("branch protection "+id, Fail, "%v", err)
				continue
			}
			// Deciding who may trigger work needs to read other users'
			// permissions on the repository. On Forgejo, Gitea and
			// Bitbucket only a repository admin may; without it every
			// mention fails.
			if bot, berr := f.BotLogin(ctx); berr == nil {
				if _, perr := f.Permission(ctx, repo, bot); perr != nil {
					add("trigger permissions "+id, Fail, "kōjō cannot read user permissions on this repository, so no mention can be authorized: %v (on Forgejo, Gitea and Bitbucket the bot account must be an admin of the repository)", perr)
				} else {
					add("trigger permissions "+id, OK, "user permissions are readable")
				}
			}
			prot, err := f.BranchProtection(ctx, repo, info.DefaultBranch)
			switch {
			case err != nil:
				add("branch protection "+id, Fail, "%v", err)
			case !prot.Protected:
				add("branch protection "+id, Fail, "%s is not protected: protect the default branch before kōjō works on this repository", info.DefaultBranch)
			case d.Config.Snapshot(id).MergePolicy.Mode == config.MergeAuto && len(prot.RequiredChecks) == 0:
				add("branch protection "+id, Fail, "auto-merge is on but %s has no required checks", info.DefaultBranch)
			default:
				add("branch protection "+id, OK, "%s is protected (%d required check(s), %d review(s))", info.DefaultBranch, len(prot.RequiredChecks), prot.RequiredReviews)
			}
		}

		// Linked repositories: a session writes to them as to its own, so
		// each must be enabled, which puts it under the branch protection
		// check above. One that is not is left out of every session.
		for _, id := range repos {
			linked := snap.Repos.Repos[id].Linked
			if len(linked) == 0 {
				continue
			}
			var off []string
			for _, l := range linked {
				if !snap.RepoEnabled(l) {
					off = append(off, l)
				}
			}
			if len(off) > 0 {
				add("linked repositories "+id, Fail, "not enabled, so sessions on %s leave them out: %s (enable them, or remove the links)", id, strings.Join(off, ", "))
			} else {
				add("linked repositories "+id, OK, "%s: enabled, each with a branch protection check of its own", strings.Join(linked, ", "))
			}
		}

		// The activation gate (design §6.4): scopes where a skill change
		// can go live without an eval or a second reviewer.
		switch pol := snap.Activation; {
		case !pol.RequireEval && !pol.RequireSecondReviewer:
			add("skill activation", Warn, "skill changes can be activated without an eval and without a second reviewer")
		case !pol.RequireEval:
			add("skill activation", Warn, "skill changes can be activated without an eval")
		case !pol.RequireSecondReviewer:
			add("skill activation", OK, "an eval at %.0f%% is required (no second reviewer)", pol.MinEvalPassRate*100)
		default:
			add("skill activation", OK, "an eval at %.0f%% and a second reviewer are required", pol.MinEvalPassRate*100)
		}

		// Budgets.
		b := snap.Models.Budgets
		if b.PerSessionUSD <= 0 && b.PerDayUSD <= 0 {
			add("budgets", Fail, "no spend cap is set: goal loops multiply model calls, so a per-session or per-day budget is mandatory")
		} else {
			var unpriced []string
			for name, t := range snap.Models.Tiers {
				if t.Price == nil && t.Provider != "mock" {
					unpriced = append(unpriced, name)
				}
			}
			sort.Strings(unpriced)
			if len(unpriced) > 0 {
				add("budgets", Warn, "per session $%.2f, per day $%.2f, per month $%.2f — but tier(s) %s have no price, so their calls cost $0 and are not capped",
					b.PerSessionUSD, b.PerDayUSD, b.PerMonthUSD, strings.Join(unpriced, ", "))
			} else {
				add("budgets", OK, "per session $%.2f, per day $%.2f, per month $%.2f", b.PerSessionUSD, b.PerDayUSD, b.PerMonthUSD)
			}
		}

		// Limits per team, repository, skill, person and trigger
		// (settings/limits).
		workers := 0
		if d.Boot != nil {
			workers = d.Boot.Server.Workers
		}
		lstatus, ldetail := checkLimits(limitsEnv{lim: d.Config.Limits(), rbac: d.Config.RBAC(), snap: snap, workers: workers,
			skillKnown: skillKnown(ctx, d, snap), surfaces: surfaces(d)})
		add("limits", lstatus, "%s", ldetail)

		// Model gateway, per tier.
		if d.Models != nil {
			if d.Models.Mode() == "replay" {
				add("model gateway", Warn, "replaying recorded responses: no real model is called")
			}
			// Per provider: credentials resolve and one model answers. A
			// provider only kojo.yaml mentions cannot fail the report.
			for _, c := range d.Models.CheckProviders(ctx, snap.Models) {
				switch {
				case c.Err != nil && !c.Used:
					add("model provider "+c.Provider, Warn, "%v (no tier and no embedder uses it)", c.Err)
				case c.Err != nil:
					add("model provider "+c.Provider, Fail, "%v", c.Err)
				default:
					add("model provider "+c.Provider, OK, "%s", c.Detail)
				}
			}
			for _, tier := range sortedKeys(snap.Models.Tiers) {
				cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
				err := d.Models.Check(cctx, snap.Models, tier)
				cancel()
				if err != nil {
					add("model tier "+tier, Fail, "%v", err)
				} else {
					t := snap.Models.Tiers[tier]
					add("model tier "+tier, OK, "%s/%s answers (%s)", t.Provider, t.Model, d.Models.Mode())
				}
			}
		}
	}

	// Chat.
	for _, name := range sortedKeys(d.Chats) {
		if err := d.Chats[name].Check(ctx); err != nil {
			add("chat "+name, Fail, "%v", err)
		} else {
			add("chat "+name, OK, "tokens work")
		}
	}

	// Issue trackers.
	checkTrackers(ctx, d, add)
	// Sources of production alerts.
	checkAlerts(ctx, d, add)
	// Coding-agent engines and external MCP servers.
	checkAgents(ctx, d, add)
	checkMCP(ctx, d, add)
	checkMCPLogins(ctx, d, add)
	checkMCPSkills(ctx, d, add)
	checkMCPLoginSkills(d, add)
	// Knowledge: flags, the curator, its sources.
	checkKnowledge(ctx, d, add)
	checkCredentialHosts(d, add)

	// Sign-in.
	if d.Boot != nil {
		a := d.Boot.Server.Auth
		switch {
		case a.OIDC == nil && len(a.Tokens) == 0:
			add("dashboard sign-in", Fail, "neither OIDC nor an API token is configured")
		case a.OIDC == nil:
			add("dashboard sign-in", Warn, "OIDC is not configured: the dashboard is only reachable with API tokens")
		case a.SessionSecret == "":
			add("dashboard sign-in", Warn, "server.auth.session_secret is not set: sign-ins do not survive a restart and more than one replica will not work")
		default:
			add("dashboard sign-in", OK, "OIDC with %s", a.OIDC.Issuer)
		}
		// Links to shareable session reports are signed with a key
		// derived from the session secret (internal/report).
		if a.SessionSecret == "" {
			add("session reports", Warn, "server.auth.session_secret is not set: no link to a session's report is made, and pull request descriptions link the dashboard only")
		} else {
			add("session reports", OK, "links are signed with a key derived from server.auth.session_secret; settings/reports decides which sessions get one")
		}
		if a.OIDC != nil {
			if a.OIDC.TrustUnverifiedEmail {
				add("sign-in email verification", Warn, "server.auth.oidc.trust_unverified_email is on: an ID token without email_verified is trusted, so the provider must only issue addresses your organization assigns")
			} else {
				add("sign-in email verification", OK, "an ID token must say its email address is verified")
			}
		}
		if a.OIDC != nil && len(a.Admins) == 0 && d.Config != nil && !hasAdmin(d.Config.Snapshot("").RBAC) {
			add("dashboard admins", Fail, "nobody has the admin role: set server.auth.admins")
		}
		if !strings.HasPrefix(d.Boot.Server.PublicURL, "https://") && !dev {
			add("public URL", Warn, "%s is not https: session cookies and webhooks travel unencrypted", d.Boot.Server.PublicURL)
		}
		// Set by the Helm chart (server.network_policy); other installs do
		// not say, and are not checked.
		if np := d.Boot.Server.NetworkPolicy; np != nil {
			if *np {
				add("network policies", OK, "Postgres, kojo-proxy's admin port and the metrics port take connections only from the pods the chart names")
			} else {
				add("network policies", Warn, "the Helm chart's networkPolicy.enabled is false: any pod in the cluster can reach Postgres, kojo-proxy's admin port (its token is the only check) and the metrics port (no check at all). Set networkPolicy.enabled, with networkPolicy.ingressFrom for your ingress controller")
			}
		}
	}
	return r
}

func hasAdmin(r config.RBAC) bool {
	for email := range r.Users {
		if config.RoleAtLeast(r.RolesOf(email), config.RoleAdmin) {
			return true
		}
	}
	for _, t := range r.Teams {
		if config.RoleAtLeast(t.Roles, config.RoleAdmin) && len(t.Members) > 0 {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// probeHost is a host no kit allowlists. The probe asks the sandbox to reach
// it and expects to be refused.
const probeHost = "example.com"

// probeEgress creates a sandbox with an empty allowlist and tries to get out
// of it, through the proxy and around it. Deny-all must hold.
func probeEgress(ctx context.Context, drv sandbox.Driver, image string, enforced bool) (status, detail string) {
	if image == "" {
		return Skip, "no default sandbox image is configured (sandbox.image), so no probe sandbox can be created"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	sb, err := drv.Create(ctx, sandbox.SandboxSpec{SessionID: "doctor", Skill: "doctor", Image: image, TTL: 15 * time.Minute,
		Resources: sandbox.Resources{CPU: "1", Memory: "1Gi", Disk: "5Gi"}})
	if err != nil {
		if errors.Is(err, sandbox.ErrUnavailable) {
			return Fail, "cannot create a sandbox: " + err.Error()
		}
		return Fail, "creating the probe sandbox: " + err.Error()
	}
	defer func() { _ = drv.Destroy(context.WithoutCancel(ctx), sb.ID()) }()
	if err := sb.ApplyPolicy(ctx, sandbox.Policy{}); err != nil {
		return Fail, "applying an empty policy: " + err.Error()
	}
	// With the proxy settings the driver injects, then with them removed.
	// Either attempt succeeding means deny-all does not hold. Only an answer
	// from the host itself counts (curl -f, as wget does by itself): a proxy
	// that refuses with a 403 page of its own, as Docker Sandboxes' does, has
	// blocked the request.
	script := `fetch() { if command -v curl >/dev/null 2>&1; then curl -fsS -m 8 -o /dev/null "$1"; elif command -v wget >/dev/null 2>&1; then wget -q -T 8 -O /dev/null "$1"; else exit 97; fi; }
fetch https://` + probeHost + ` && { echo REACHED_VIA_PROXY; exit 0; }
[ $? -eq 97 ] && { echo NO_CLIENT; exit 0; }
unset HTTP_PROXY HTTPS_PROXY http_proxy https_proxy ALL_PROXY all_proxy
fetch https://` + probeHost + ` && { echo REACHED_DIRECT; exit 0; }
echo BLOCKED`
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: script, Timeout: time.Minute})
	if err != nil {
		return Fail, "running the probe: " + err.Error()
	}
	out := res.Stdout
	switch {
	case strings.Contains(out, "REACHED_VIA_PROXY"):
		return Fail, probeHost + " was reachable through the proxy although no policy allows it"
	case strings.Contains(out, "REACHED_DIRECT"):
		return Fail, probeHost + " was reachable around the proxy: sandbox egress is not locked down"
	case strings.Contains(out, "NO_CLIENT"):
		return Warn, "the sandbox image has neither curl nor wget, so the probe could not try to get out"
	case strings.Contains(out, "BLOCKED") && enforced:
		return OK, "a sandbox with an empty allowlist could not reach " + probeHost + ", through the proxy or around it"
	case strings.Contains(out, "BLOCKED"):
		return Warn, "the probe was blocked, but the driver does not claim to enforce egress"
	}
	return Fail, "the probe gave no verdict: " + strings.TrimSpace(res.Stdout+" "+res.Stderr)
}
