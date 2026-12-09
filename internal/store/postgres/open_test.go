package postgres_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store/postgres"
)

// The config watcher holds one connection for good, and a lead, a campaign
// update or a login update holds one while its calls need another, so a
// pool under 3 can run dry: Open refuses one before connecting.
func TestOpenRefusesAPoolUnderThree(t *testing.T) {
	ctx := context.Background()
	for _, n := range []string{"1", "2"} {
		_, err := postgres.Open(ctx, postgres.Options{URL: "postgres://kojo@127.0.0.1:1/kojo?pool_max_conns=" + n})
		require.ErrorContains(t, err, "at least 3 connections, not "+n, "the URL's pool size counts")
	}
	_, err := postgres.Open(ctx, postgres.Options{URL: "postgres://kojo@127.0.0.1:1/kojo", MaxConns: 2})
	require.ErrorContains(t, err, "at least 3 connections, not 2")
	require.ErrorContains(t, err, "the config watcher holds one")
}
