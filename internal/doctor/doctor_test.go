package doctor_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

func status(r *doctor.Report, name string) string {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.Status
		}
	}
	return "(missing)"
}

func TestDoctor(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	cfg := config.NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Dev: true, Server: config.Server{PublicURL: "http://localhost:8080"},
		Models: config.Models{Tiers: map[string]config.Tier{"fast": {Provider: "anthropic", Model: "a"}, "strong": {Provider: "anthropic", Model: "b"}}}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))

	f := forgetest.New("forgejo")
	guarded := f.AddRepo("acme/guarded", "main", map[string]string{"a": "b"})
	open := f.AddRepo("acme/open", "main", map[string]string{"a": "b"})
	f.SetProtection(guarded, "main", forge.Protection{Protected: true, RequiredChecks: []string{"ci"}, RequiredReviews: 1})
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		guarded.String(): {Enabled: true, Linked: []string{open.String()}}, open.String(): {Enabled: true, Linked: []string{"forgejo/acme/off"}},
		"forgejo/acme/off": {Enabled: false}}}, "test", "")
	require.NoError(t, err)

	r := doctor.Run(ctx, doctor.Deps{Boot: boot, Store: st, Config: cfg, Driver: fake.New(), Forges: map[string]forge.Forge{"forgejo": f}, SkipProbe: true})
	assert.False(t, r.OK)
	assert.Equal(t, doctor.Fail, status(r, "mode"), "dev mode fails a production check")
	assert.Equal(t, doctor.Warn, status(r, "database"), "a store that does not persist is called out")
	assert.Equal(t, doctor.Fail, status(r, "sandbox isolation"), "the fake driver isolates nothing")
	assert.Equal(t, doctor.Fail, status(r, "sandbox egress"))
	assert.Equal(t, doctor.OK, status(r, "forge forgejo"))
	assert.Equal(t, doctor.OK, status(r, "branch protection "+guarded.String()))
	assert.Equal(t, doctor.OK, status(r, "trigger permissions "+guarded.String()))
	assert.Equal(t, doctor.Fail, status(r, "branch protection "+open.String()), "an enabled repository without branch protection is refused")
	assert.Equal(t, "(missing)", status(r, "branch protection forgejo/acme/off"), "disabled repositories are not checked")
	assert.Equal(t, doctor.OK, status(r, "linked repositories "+guarded.String()), "a linked repository that is enabled is checked as one")
	assert.Equal(t, doctor.Fail, status(r, "linked repositories "+open.String()), "a linked repository that is not enabled is left out of sessions")
	assert.Equal(t, doctor.Fail, status(r, "budgets"), "no spend cap at all is a failure")
	assert.Equal(t, doctor.Warn, status(r, "skill activation"))
	assert.Equal(t, doctor.Fail, status(r, "dashboard sign-in"))
	assert.Equal(t, doctor.Warn, status(r, "session reports"), "without a session secret no report link is signed")

	// Budgets set but tiers unpriced: the cap cannot bound anything.
	m := cfg.Snapshot("").Models
	m.Budgets = config.Budgets{PerSessionUSD: 10}
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjModels, m, "test", "")
	require.NoError(t, err)
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjActivation, config.ActivationPolicy{RequireEval: true, MinEvalPassRate: 0.7, RequireSecondReviewer: true}, "test", "")
	require.NoError(t, err)
	f.SetError("Check", assert.AnError)
	f.SetError("Permission", assert.AnError)
	r = doctor.Run(ctx, doctor.Deps{Boot: boot, Store: st, Config: cfg, Driver: fake.New(), Forges: map[string]forge.Forge{"forgejo": f}, SkipProbe: true})
	assert.Equal(t, doctor.Warn, status(r, "budgets"))
	assert.Equal(t, doctor.OK, status(r, "skill activation"))
	assert.Equal(t, doctor.Fail, status(r, "forge forgejo"))
	assert.Equal(t, doctor.Fail, status(r, "trigger permissions "+guarded.String()),
		"a bot that cannot read user permissions cannot authorize any mention")

	// An identity provider trusted without email_verified is called out.
	assert.Equal(t, "(missing)", status(r, "sign-in email verification"))
	oidcBoot := *boot
	oidcBoot.Server.Auth.OIDC = &config.OIDC{Issuer: "https://login.example.test", ClientID: "kojo"}
	r = doctor.Run(ctx, doctor.Deps{Boot: &oidcBoot, Store: st, Config: cfg, Driver: fake.New(), SkipProbe: true})
	assert.Equal(t, doctor.OK, status(r, "sign-in email verification"))
	oidcBoot.Server.Auth.OIDC.TrustUnverifiedEmail = true
	r = doctor.Run(ctx, doctor.Deps{Boot: &oidcBoot, Store: st, Config: cfg, Driver: fake.New(), SkipProbe: true})
	assert.Equal(t, doctor.Warn, status(r, "sign-in email verification"))

	// Nothing configured: the report still comes back, with what is missing.
	r = doctor.Run(ctx, doctor.Deps{})
	assert.Equal(t, doctor.Skip, status(r, "database"))
	assert.Equal(t, doctor.Skip, status(r, "sandbox driver"))
}

// The Helm chart says in kojo.yaml whether its NetworkPolicies are on. Off,
// any pod in the cluster can reach Postgres, kojo-proxy's admin port and the
// metrics port, and doctor says so; an install that does not say is not
// checked.
func TestDoctorNetworkPolicy(t *testing.T) {
	ctx := context.Background()
	run := func(np *bool) *doctor.Report {
		return doctor.Run(ctx, doctor.Deps{Boot: &config.Boot{Server: config.Server{PublicURL: "https://kojo.example.com", NetworkPolicy: np}}})
	}
	off, on := false, true
	r := run(&off)
	assert.Equal(t, doctor.Warn, status(r, "network policies"))
	for _, c := range r.Checks {
		if c.Name == "network policies" {
			assert.Contains(t, c.Detail, "Postgres")
			assert.Contains(t, c.Detail, "admin port")
			assert.Contains(t, c.Detail, "metrics")
			assert.Contains(t, c.Detail, "networkPolicy.enabled")
		}
	}
	assert.Equal(t, doctor.OK, status(run(&on), "network policies"))
	assert.Equal(t, "(missing)", status(run(nil), "network policies"), "an install that does not say is not checked")
}
