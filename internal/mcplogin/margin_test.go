package mcplogin

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// A login whose access tokens live a minute or less is refreshed when
// less than half its lifetime is left, as a client credentials token is
// (tokenMargin), not before every request: with a flat minute, a token of
// 30 seconds was always due.
func TestAShortLivedLoginIsNotRefreshedOnEveryRequest(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{AccessTTL: 30 * time.Second}, config.MCPOAuth{}, Deps{})
	assert.Equal(t, 30*time.Second, e.sealed(t, e.row(t)).Lifetime, "the sealed part keeps the token's lifetime")
	from := len(e.fake.Seen())
	c, _ := e.works(t, "a dial with the whole lifetime left")
	whoami(t, c)
	whoami(t, c)
	assert.Empty(t, e.refreshRequests(from), "30 s left of 30: not due")
	assert.Empty(t, rec.list())

	e.clock.Add(20 * time.Second)
	whoami(t, c)
	require.Len(t, e.refreshRequests(from), 1, "10 s left, under half of 30: due")
	assert.Equal(t, []string{"tracker ok"}, rec.list())
	assert.Equal(t, 30*time.Second, e.sealed(t, e.row(t)).Lifetime, "the refreshed token's lifetime")
	whoami(t, c)
	assert.Len(t, e.refreshRequests(from), 1, "the new token is not due")
}

// A login sealed before the lifetime was kept is refreshed with a minute
// left, as before.
func TestALoginWithoutItsLifetimeKeepsTheMinute(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{AccessTTL: 30 * time.Second}, config.MCPOAuth{}, Deps{})
	e.setRow(t, func(l *store.MCPLogin) {
		s := e.sealed(t, l)
		s.Lifetime = 0
		var err error
		l.Sealed, l.KeyID, err = e.r.sealJSON(s, loginAAD(l))
		require.NoError(t, err)
	})
	from := len(e.fake.Seen())
	c, _ := e.works(t, "a dial of a login sealed without its lifetime")
	whoami(t, c)
	assert.NotEmpty(t, e.refreshRequests(from), "30 s left, under a minute: due")
	assert.Contains(t, rec.list(), "tracker ok")
}
