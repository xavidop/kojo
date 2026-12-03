package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/test/slackmock"
)

func TestUserFlag(t *testing.T) {
	t.Parallel()
	var users userFlags
	require.NoError(t, users.Set("U1,Ana Ruiz,ana@example.com"))
	require.NoError(t, users.Set(" U2 , bob , bob@example.com "))
	assert.Equal(t, userFlags{
		{ID: "U1", Name: "ana.ruiz", RealName: "Ana Ruiz", Email: "ana@example.com"},
		{ID: "U2", Name: "bob", RealName: "bob", Email: "bob@example.com"},
	}, users)
	assert.Equal(t, "2 users", users.String())

	require.Error(t, users.Set("U3"))
	require.Error(t, users.Set(",name,mail"))
	var _ []slackmock.User = users
}

func TestServe(t *testing.T) {
	t.Parallel()
	require.Error(t, serve(context.Background(), []string{"-no-such-flag"}))
	require.NoError(t, serve(context.Background(), []string{"-h"}))
	require.Error(t, serve(context.Background(), []string{"-listen", "not-an-address"}))

	// It serves until its context ends, then stops cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, []string{"-listen", "127.0.0.1:0", "-signing-secret", "s"}) }()
	select {
	case err := <-done:
		t.Fatalf("serve returned early: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
}
