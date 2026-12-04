package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestServe(t *testing.T) {
	t.Parallel()
	require.Error(t, serve(context.Background(), []string{"-no-such-flag"}))
	require.NoError(t, serve(context.Background(), []string{"-h"}))
	require.Error(t, serve(context.Background(), []string{"-org", ""}))
	require.Error(t, serve(context.Background(), []string{"-listen", "not-an-address"}))

	// It serves until its context ends, then stops cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, []string{"-listen", "127.0.0.1:0", "-token", "t"}) }()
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
