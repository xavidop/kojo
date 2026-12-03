package config_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

func TestMemorySettingsDecodeAndValidate(t *testing.T) {
	v, err := config.DecodeObject(config.ObjMemory, []byte(`{}`))
	require.NoError(t, err)
	ms := v.(config.MemorySettings)
	assert.True(t, ms.Learns(), "learning is on unless it is turned off")
	assert.True(t, ms.PersonalOn())

	v, err = config.DecodeObject(config.ObjMemory, []byte(`{"learn_from_reviews":false,"personal":false,
		"identities":[{"email":"Ana@Example.com","logins":["github:Ana","slack:U02ABC"]}]}`))
	require.NoError(t, err)
	ms = v.(config.MemorySettings)
	assert.False(t, ms.Learns())
	assert.False(t, ms.PersonalOn())
	assert.Equal(t, "ana@example.com", ms.EmailOf("github:ana"), "logins and emails compare without case")
	assert.Equal(t, "ana@example.com", ms.EmailOf("SLACK:u02abc"))
	assert.Empty(t, ms.EmailOf("gitlab:ana"), "a login on another surface is another account")
	assert.Empty(t, ms.EmailOf("github:bo"))

	for name, body := range map[string]string{
		"unknown field":            `{"learn":true}`,
		"not an email":             `{"identities":[{"email":"ana","logins":["github:ana"]}]}`,
		"no logins":                `{"identities":[{"email":"ana@example.com","logins":[]}]}`,
		"login without a surface":  `{"identities":[{"email":"ana@example.com","logins":["ana"]}]}`,
		"an email as a login":      `{"identities":[{"email":"ana@example.com","logins":["email:bo@example.com"]}]}`,
		"one login for two people": `{"identities":[{"email":"ana@example.com","logins":["github:ana"]},{"email":"bo@example.com","logins":["GitHub:Ana"]}]}`,
	} {
		_, err := config.DecodeObject(config.ObjMemory, []byte(body))
		assert.Error(t, err, name)
	}
	// The same login twice for the same person is only redundant.
	_, err = config.DecodeObject(config.ObjMemory, []byte(`{"identities":[{"email":"ana@example.com","logins":["github:ana"]},{"email":"ANA@example.com","logins":["github:ana"]}]}`))
	assert.NoError(t, err)
}

// The learning switch is the org's, a repository can override it, and the
// identities and the personal switch are only ever the org's.
func TestMemorySettingsPerRepository(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	m := config.NewManager(st, nil)
	require.NoError(t, m.Load(ctx))
	const api, web = "github/acme/api", "github/acme/web"
	off, on := false, true

	assert.True(t, m.Snapshot(api).Memory.Learns(), "with no object at all, learning is on")
	assert.True(t, m.Snapshot(api).Memory.PersonalOn())

	orgRev, err := m.Put(ctx, store.ScopeOrg, config.ObjMemory, config.MemorySettings{
		Identities: []config.Identity{{Email: "ana@example.com", Logins: []string{"github:ana"}}}}, "admin", "")
	require.NoError(t, err)
	_, err = m.Put(ctx, store.RepoScope(api), config.ObjMemory, config.MemorySettings{LearnFromReviews: &off, Personal: &off,
		Identities: []config.Identity{{Email: "mallory@example.com", Logins: []string{"github:ana"}}}}, "admin", "")
	require.NoError(t, err)

	snap := m.Snapshot(api)
	assert.False(t, snap.Memory.Learns(), "the repository turned learning off")
	assert.True(t, snap.Memory.PersonalOn(), "a repository cannot turn personal memory off")
	assert.Equal(t, "ana@example.com", snap.Memory.EmailOf("github:ana"), "a repository cannot relink an account")
	assert.True(t, m.Snapshot(web).Memory.Learns(), "other repositories follow the org")
	assert.True(t, m.Snapshot("").Memory.Learns())

	// The org turns learning off; a repository turns it back on for itself.
	_, err = m.Put(ctx, store.ScopeOrg, config.ObjMemory, config.MemorySettings{LearnFromReviews: &off}, "admin", "")
	require.NoError(t, err)
	_, err = m.Put(ctx, store.RepoScope(web), config.ObjMemory, config.MemorySettings{LearnFromReviews: &on}, "admin", "")
	require.NoError(t, err)
	assert.False(t, m.Snapshot("").Memory.Learns())
	assert.True(t, m.Snapshot(web).Memory.Learns())
	// An empty object in the repository's scope takes the override back.
	_, err = m.Put(ctx, store.RepoScope(web), config.ObjMemory, config.MemorySettings{}, "admin", "")
	require.NoError(t, err)
	assert.False(t, m.Snapshot(web).Memory.Learns())

	// A session in flight keeps the settings it started with.
	pinned := m.SnapshotAt(ctx, web, map[string]string{"org/" + config.ObjMemory: orgRev.ID})
	assert.True(t, pinned.Memory.Learns(), "the org's earlier revision had learning on")
	assert.Equal(t, "ana@example.com", pinned.Memory.EmailOf("github:ana"))
	assert.Equal(t, orgRev.ID, pinned.Revisions["org/"+config.ObjMemory])
}
