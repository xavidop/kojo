package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
)

func TestNamedCredentialResolvesPerHost(t *testing.T) {
	e := &Engine{NamedCredentials: map[string]config.NamedCredential{
		"anthropic": {Value: "k", Header: "x-api-key", Format: "%s"},
	}}
	got, err := e.Credentials().Resolve(context.Background(), "s1", sandbox.CredentialRef{Name: "anthropic", Hosts: []string{"api.anthropic.com"}})
	require.NoError(t, err)
	assert.Equal(t, []sandbox.HostCredential{{Name: "anthropic", Host: "api.anthropic.com", Header: "x-api-key", Value: "k", Placeholder: "kojo-placeholder-anthropic"}}, got)
}

func TestNamedCredentialNeedsHosts(t *testing.T) {
	e := &Engine{NamedCredentials: map[string]config.NamedCredential{"anthropic": {Value: "k"}}}
	_, err := e.Credentials().Resolve(context.Background(), "s1", sandbox.CredentialRef{Name: "anthropic"})
	require.ErrorContains(t, err, "anthropic")
}

func TestUnknownCredentialStillRefused(t *testing.T) {
	e := &Engine{}
	_, err := e.Credentials().Resolve(context.Background(), "s1", sandbox.CredentialRef{Name: "nope", Hosts: []string{"x"}})
	require.Error(t, err)
}
