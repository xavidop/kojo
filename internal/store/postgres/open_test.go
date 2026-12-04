package postgres_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store/postgres"
)

// A campaign update holds a connection while its function calls the store,
// so a pool of one would hang it: Open refuses one before connecting.
func TestOpenRefusesAPoolOfOne(t *testing.T) {
	ctx := context.Background()
	_, err := postgres.Open(ctx, postgres.Options{URL: "postgres://kojo@127.0.0.1:1/kojo", MaxConns: 1})
	require.ErrorContains(t, err, "at least 2 connections")
	_, err = postgres.Open(ctx, postgres.Options{URL: "postgres://kojo@127.0.0.1:1/kojo?pool_max_conns=1"})
	require.ErrorContains(t, err, "at least 2 connections", "the URL's pool size counts too")
}
