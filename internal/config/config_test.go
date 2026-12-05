package config_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// designYAML is the example of design §6.5, with the keys this build names
// differently adjusted.
const designYAML = `
server:
  public_url: https://kojo.example.com
  auth:
    oidc:
      issuer: https://accounts.google.com
      client_id: ${OIDC_CLIENT_ID}
    admins: [ana@example.com]

database:
  url: ${DATABASE_URL}

forges:
  github:
    app_id: ${GITHUB_APP_ID}
    private_key_file: /secrets/github-app.pem
    webhook_secret: ${GITHUB_WEBHOOK_SECRET}

chat:
  slack:
    mode: socket          # or http
    bot_token: ${SLACK_BOT_TOKEN}
    app_token: ${SLACK_APP_TOKEN}

models:
  gateway: embedded       # or http://hikyaku:8080
  tiers:
    fast:   { provider: anthropic, model: claude-haiku-5-5 }
    strong: { provider: anthropic, model: claude-opus-5-5 }
  budgets:
    per_session_usd: 10
    per_day_usd: 200

sandbox:
  driver: k8s             # sbx | k8s
  k8s:
    runtime_class: kata
    warm_pool_size: 3
  proxy:
    admin_url: http://kojo-proxy:3129
    admin_token: ${PROXY_TOKEN}
    # ca_cert_file: ${NOT_SET_BUT_COMMENTED_OUT}

defaults:
  merge_policy: draft_only
  skills_repo: github/my-org/.factory

seed:
  skills_source:
    org: dashboard
    repo: git
  activation:
    require_eval: true
    min_eval_pass_rate: 0.7
`

func designEnv() map[string]string {
	return map[string]string{
		"OIDC_CLIENT_ID": "client", "DATABASE_URL": "postgres://kojo:p#ss: word@db/kojo", "GITHUB_APP_ID": "12345",
		"GITHUB_WEBHOOK_SECRET": "hook", "SLACK_BOT_TOKEN": "xoxb-1", "SLACK_APP_TOKEN": "xapp-1", "PROXY_TOKEN": "proxy-admin-token",
	}
}

func lookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestParseDesignExample(t *testing.T) {
	b, err := config.Parse([]byte(designYAML), lookup(designEnv()))
	require.NoError(t, err)
	assert.Equal(t, "postgres://kojo:p#ss: word@db/kojo", b.Database.URL, "a value with # and ': ' stays one scalar")
	assert.Equal(t, "12345", b.Forges.GitHub.AppID, "a numeric value still decodes into a string field")
	assert.Equal(t, ":8080", b.Server.Listen)
	assert.Equal(t, 4, b.Server.Workers)
	assert.Equal(t, "remote", b.Sandbox.Proxy.Mode, "the k8s driver defaults to a remote proxy")
	assert.Equal(t, 3, b.Sandbox.K8s.WarmPoolSize)
	assert.Equal(t, 4*time.Hour, b.Sandbox.TTL.D())
	assert.Equal(t, config.MergeDraftOnly, b.Defaults.MergePolicy)
	assert.Equal(t, []string{"github"}, b.ForgeNames())
	assert.InDelta(t, 0.7, b.Seed.Activation.MinEvalPassRate, 1e-9)

	red := b.Redacted()
	assert.Equal(t, "***", red.Forges.GitHub.WebhookSecret)
	assert.NotContains(t, red.Database.URL, "word")
	assert.Equal(t, "hook", b.Forges.GitHub.WebhookSecret, "redaction works on a copy")
}

func TestInterpolate(t *testing.T) {
	env := lookup(map[string]string{"A": "1", "PEM": "-----BEGIN KEY-----\nabc\n-----END KEY-----\n", "N": "8"})
	out, err := config.Parse([]byte(`
dev: true
server:
  public_url: "http://localhost:${PORT:-8080}"
  workers: ${N}
database: { url: "postgres://localhost/kojo" }
forges:
  github:
    app_id: "${A}"
    private_key: ${PEM}
    webhook_secret: "cost: $$5"
models: { recordings: /rec, tiers: { fast: { provider: mock, model: m }, strong: { provider: mock, model: m } } }
sandbox: { driver: fake }
`), env)
	require.NoError(t, err)
	assert.Equal(t, "http://localhost:8080", out.Server.PublicURL, "a default applies when the variable is unset")
	assert.Equal(t, 8, out.Server.Workers, "an unquoted reference keeps YAML typing")
	assert.Equal(t, "-----BEGIN KEY-----\nabc\n-----END KEY-----\n", out.Forges.GitHub.PrivateKey, "a multi-line value survives")
	assert.Equal(t, "cost: $5", out.Forges.GitHub.WebhookSecret, "$$ is a literal dollar")

	_, err = config.Parse([]byte("server: { public_url: ${ONE} }\n"), lookup(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be quoted", "the cryptic YAML error gets a hint")

	_, err = config.Parse([]byte("server:\n  public_url: ${ONE}\ndatabase:\n  url: \"${TWO}\"\n# ${COMMENTED}\n"), lookup(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ONE, TWO", "every missing variable is named at once")
	assert.NotContains(t, err.Error(), "COMMENTED")
}

func TestParseRejects(t *testing.T) {
	base := func(mutate string) string {
		return `
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
` + mutate
	}
	_, err := config.Parse([]byte(base("")), lookup(nil))
	require.NoError(t, err, "the base document is valid")

	cases := map[string]string{
		"unknown key":             "surprise: true\n",
		"insecure driver":         "sandbox: { driver: docker }\n",
		"unknown driver":          "sandbox: { driver: vagrant }\n",
		"git skills without repo": "seed: { skills_source: { org: git } }\n",
		"bad merge policy":        "defaults: { merge_policy: yolo }\n",
		"missing strong tier":     "models: { tiers: { fast: { provider: anthropic, model: a } } }\n",
		"unknown provider":        "models: { tiers: { fast: { provider: skynet, model: a }, strong: { provider: anthropic, model: b } } }\n",
		"mock mixed with real":    "models: { recordings: /r, tiers: { fast: { provider: mock, model: a }, strong: { provider: anthropic, model: b } } }\n",
		"remote proxy no token":   "sandbox: { driver: sbx, proxy: { mode: remote } }\n",
		"slack socket no app tok": "chat: { slack: { bot_token: xoxb } }\n",
		"no sign-in":              "server: { public_url: https://k.example }\n",
		"short token":             "server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: short }] } }\n",
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(base(mutate)), lookup(nil))
			assert.Error(t, err)
		})
	}
}

func TestApprovalTimeout(t *testing.T) {
	v, err := config.DecodeObject(config.ObjMergePolicy, []byte(`{"mode":"ask","approval_timeout":"45m"}`))
	require.NoError(t, err)
	assert.Equal(t, 45*time.Minute, v.(config.MergePolicy).ApprovalTimeout.D())

	for _, bad := range []string{`"30s"`, `"-1h"`, `"soon"`, `90`} {
		_, err := config.DecodeObject(config.ObjMergePolicy, []byte(`{"mode":"ask","approval_timeout":`+bad+`}`))
		assert.Error(t, err, bad)
	}

	var p config.MergePolicy
	p.ApplyDefaults()
	assert.Equal(t, config.DefaultApprovalTimeout, p.ApprovalTimeout.D())
	assert.Less(t, config.DefaultApprovalTimeout, 4*time.Hour, "below the default sandbox lifetime")
}

func TestRuntimeObjects(t *testing.T) {
	_, err := config.DecodeObject(config.ObjMergePolicy, []byte(`{"mode":"auto_merge","surprise":1}`))
	assert.Error(t, err, "unknown fields are refused")
	_, err = config.DecodeObject(config.ObjEgress, []byte(`{"allowed_hosts":["*"],"allowed_credentials":[]}`))
	assert.Error(t, err, "a bare wildcard would turn deny-all into allow-all")
	_, err = config.DecodeObject(config.ObjSchedules, []byte(`{"schedules":[{"name":"x","cron":"every day","skill":"triage"}]}`))
	assert.Error(t, err)
	_, err = config.DecodeObject(config.ObjSchedules, []byte(`{"schedules":[{"name":"x","cron":"0 9 * * 1","timezone":"Europe/Madrid","skill":"triage"}]}`))
	assert.NoError(t, err)
	_, err = config.DecodeObject(config.ObjRBAC, []byte(`{"users":{"ana@example.com":["root"]}}`))
	assert.Error(t, err)
	_, err = config.DecodeObject("settings/unknown", []byte(`{}`))
	assert.Error(t, err)

	for _, ok := range []string{"github.com", "*.example.com", "forgejo", "localhost", "registry.internal",
		"host:443", "forgejo:3000", "*.example.com:8443", "localhost:65535"} {
		assert.NoError(t, config.ValidHostPattern(ok), ok)
	}
	for _, bad := range []string{"*", "", "*.", "a/b", "user@host", "*.*.example.com", ".example.com",
		"host:", "host:0", "host:65536", "host:0443", "host:https", ":443", "*:443", "[::1]:443", "host:443:1"} {
		assert.Error(t, config.ValidHostPattern(bad), bad)
	}
	assert.True(t, config.HostAllowed([]string{"*.example.com", "github.com"}, "API.example.com"))
	assert.False(t, config.HostAllowed([]string{"*.example.com"}, "example.com"))
	assert.False(t, config.HostAllowed([]string{"*.example.com"}, "evilexample.com"))
	// An entry without a port is for 443 and 80: it neither covers nor is
	// covered by one that names a port.
	assert.True(t, config.HostAllowed([]string{"forgejo:3000"}, "forgejo:3000"))
	assert.True(t, config.HostAllowed([]string{"*.example.com:8443"}, "api.example.com:8443"))
	assert.False(t, config.HostAllowed([]string{"github.com"}, "github.com:8443"))
	assert.False(t, config.HostAllowed([]string{"*.example.com"}, "api.example.com:22"))
	assert.False(t, config.HostAllowed([]string{"forgejo:3000"}, "forgejo"))
	assert.False(t, config.HostAllowed([]string{"forgejo:3000"}, "forgejo:3001"))

	rbac := config.RBAC{Users: map[string][]string{"Ana@Example.com": {"viewer"}},
		Teams: map[string]config.Team{"core": {Members: []string{"ana@example.com"}, Roles: []string{"operator"}}}}
	assert.True(t, config.RoleAtLeast(rbac.RolesOf("ana@example.com"), config.RoleOperator))
	assert.False(t, config.RoleAtLeast(rbac.RolesOf("ana@example.com"), config.RoleAdmin))
	assert.False(t, config.RoleAtLeast(rbac.RolesOf("bo@example.com"), config.RoleViewer))
}

func TestManagerRevisionsHotReloadAndRollback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := memory.New()
	boot, err := config.Parse([]byte(designYAML), lookup(designEnv()))
	require.NoError(t, err)

	// Two replicas over one store.
	a, b := config.NewManager(st, nil), config.NewManager(st, nil)
	require.NoError(t, a.Load(ctx))
	require.NoError(t, a.Seed(ctx, boot, []string{"github.com"}))
	require.NoError(t, b.Load(ctx))
	reloaded := make(chan store.ConfigChange, 8)
	b.Subscribe(func(c store.ConfigChange) { reloaded <- c })
	go func() { _ = b.Run(ctx) }()
	time.Sleep(50 * time.Millisecond) // let the watcher subscribe

	snap := a.Snapshot("")
	assert.Equal(t, "claude-opus-5-5", snap.Models.Tiers["strong"].Model)
	assert.Equal(t, config.MergeDraftOnly, snap.MergePolicy.Mode)
	assert.Equal(t, "write", snap.MergePolicy.TriggerPermission)
	assert.Contains(t, snap.Egress.AllowedHosts, "github.com")
	assert.Equal(t, []string{"github"}, snap.Egress.AllowedCredentials)
	assert.Equal(t, []string{"admin"}, snap.RBAC.RolesOf("ana@example.com"), "kojo.yaml's admins are seeded")
	assert.True(t, snap.Activation.RequireEval)
	first := snap.Revisions["org/"+config.ObjModels]
	require.NotEmpty(t, first)

	// Seeding again changes nothing: after the first start the dashboard owns the values.
	require.NoError(t, a.Seed(ctx, boot, nil))
	hist, err := st.ListRevisions(ctx, store.ScopeOrg, config.ObjModels, 0)
	require.NoError(t, err)
	assert.Len(t, hist, 1)

	// A change on replica A reaches replica B without a restart.
	m := snap.Models
	m.Budgets.PerDayUSD = 50
	rev, err := a.Put(ctx, store.ScopeOrg, config.ObjModels, m, "ana@example.com", "lower the cap")
	require.NoError(t, err)
	select {
	case c := <-reloaded:
		assert.Equal(t, rev.ID, c.RevisionID)
	case <-time.After(5 * time.Second):
		t.Fatal("replica B was not told")
	}
	assert.InDelta(t, 50, b.Snapshot("").Models.Budgets.PerDayUSD, 1e-9)

	// The same content again is not a new revision.
	_, err = a.Put(ctx, store.ScopeOrg, config.ObjModels, m, "ana@example.com", "")
	assert.ErrorIs(t, err, config.ErrUnchanged)

	// A session that started before the change keeps what it started with.
	old := a.SnapshotAt(ctx, "", snap.Revisions)
	assert.InDelta(t, 200, old.Models.Budgets.PerDayUSD, 1e-9)

	// Invalid content is refused and nothing is written.
	_, err = a.PutRaw(ctx, store.ScopeOrg, config.ObjModels, json.RawMessage(`{"tiers":{}}`), "ana", "")
	assert.Error(t, err)

	// Rollback is one call and is audited.
	back, err := a.Rollback(ctx, first, "bo@example.com")
	require.NoError(t, err)
	assert.Equal(t, first, back.ID)
	assert.InDelta(t, 200, a.Snapshot("").Models.Budgets.PerDayUSD, 1e-9)
	audit, err := st.ListAudit(ctx, store.AuditFilter{Action: "config."})
	require.NoError(t, err)
	assert.Equal(t, "config.rollback", audit[0].Action)
	assert.Equal(t, "bo@example.com", audit[0].Actor)

	// A repository overrides the merge policy; auto-merge needs the admin's opt-in.
	repo := "github/acme/api"
	_, err = a.Put(ctx, store.RepoScope(repo), config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAuto}, "git:abc", "")
	require.NoError(t, err)
	assert.Equal(t, config.MergeAsk, a.Snapshot(repo).MergePolicy.Mode, "a repository cannot opt itself into auto-merge")
	_, err = a.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{repo: {Enabled: true, AllowAutoMerge: true}}}, "ana", "")
	require.NoError(t, err)
	assert.Equal(t, config.MergeAuto, a.Snapshot(repo).MergePolicy.Mode)
	assert.Equal(t, config.MergeDraftOnly, a.Snapshot("").MergePolicy.Mode, "the org's policy is unchanged")

	// Export and apply round-trip; applying the same document changes nothing.
	exp, err := a.Export()
	require.NoError(t, err)
	res, err := a.Apply(ctx, exp, "ci", false)
	require.NoError(t, err)
	for _, r := range res {
		assert.False(t, r.Changed, "%s/%s", r.Scope, r.Object)
	}
	fresh := config.NewManager(memory.New(), nil)
	res, err = fresh.Apply(ctx, exp, "ci", true)
	require.NoError(t, err)
	assert.NotEmpty(t, res)
	assert.Empty(t, fresh.ActiveAll(), "a dry run writes nothing")
	res, err = fresh.Apply(ctx, exp, "ci", false)
	require.NoError(t, err)
	assert.Len(t, fresh.ActiveAll(), len(res), "a new install is seeded from an export")
}

// PutRawIf writes only over the revision it was given: a write made from a
// revision that is no longer active is refused, and nothing is written.
func TestPutRawIfRefusesAStaleBase(t *testing.T) {
	ctx := context.Background()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(ctx))
	r1, err := m.Put(ctx, store.ScopeOrg, config.ObjLimits, config.Limits{Repos: map[string]config.Limit{"github/acme/api": {MaxRunning: 1}}}, "ana", "")
	require.NoError(t, err)

	r2, err := m.PutRawIf(ctx, r1.ID, store.ScopeOrg, config.ObjLimits, json.RawMessage(`{"repos":{"github/acme/api":{"max_running":2}}}`), "ana", "two")
	require.NoError(t, err)
	assert.NotEqual(t, r1.ID, r2.ID)

	_, err = m.PutRawIf(ctx, r1.ID, store.ScopeOrg, config.ObjLimits, json.RawMessage(`{"repos":{"github/acme/api":{"max_running":3}}}`), "bo", "three")
	require.ErrorIs(t, err, store.ErrConflict)
	assert.NotContains(t, err.Error(), "config: ", "not a validation error")
	cur, ok := m.Active(store.ScopeOrg, config.ObjLimits)
	require.True(t, ok)
	assert.Equal(t, r2.ID, cur.ID, "nothing was written")
	assert.Equal(t, 2, m.Limits().Repos["github/acme/api"].MaxRunning)

	_, err = m.PutRawIf(ctx, "rev_unknown", store.ScopeOrg, config.ObjLimits, json.RawMessage(`{}`), "bo", "")
	assert.ErrorIs(t, err, store.ErrConflict)

	// An object without a revision yet is written over the base "".
	_, err = m.PutRawIf(ctx, "", store.ScopeOrg, config.ObjPlan, json.RawMessage(`{"mode":"always"}`), "ana", "")
	require.NoError(t, err)
}
