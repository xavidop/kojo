package k8s

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// The proxy client calls a policy's Refresh when it sends the policy again
// after kojo-proxy restarted: it resolves the credentials anew while the
// claim exists, and says the sandbox is gone once it is not.
func TestPolicyRefresh(t *testing.T) {
	var n atomic.Int32
	counting := sandbox.CredentialSourceFunc(func(ctx context.Context, sessionID string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		out, err := testCreds.Resolve(ctx, sessionID, ref)
		call := n.Add(1)
		for i := range out {
			out[i].Value = fmt.Sprintf("%s-%d", secretValue, call)
		}
		return out, err
	})
	e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) { o.Credentials = counting }))
	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)

	pol, ok := e.proxy.policy(sb.ID())
	require.True(t, ok)
	require.NotNil(t, pol.Refresh, "the policy Create sets can be refreshed")
	creds, err := pol.Refresh(ctx)
	require.NoError(t, err)
	require.Len(t, creds, len(pol.Credentials))
	assert.Equal(t, pol.Credentials[0].Name, creds[0].Name)
	assert.Equal(t, pol.Credentials[0].Host, creds[0].Host)
	assert.NotEqual(t, pol.Credentials[0].Value, creds[0].Value, "resolved again, not the value the policy carried")

	// ApplyPolicy's Refresh resolves that policy's references.
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{
		EgressAllow: []string{"registry.npmjs.org"},
		Credentials: []sandbox.CredentialRef{{Name: "npm", Hosts: []string{"registry.npmjs.org"}}},
	}))
	pol, _ = e.proxy.policy(sb.ID())
	require.NotNil(t, pol.Refresh)
	creds, err = pol.Refresh(ctx)
	require.NoError(t, err)
	require.Len(t, creds, 1)
	assert.Equal(t, "npm", creds[0].Name)

	require.NoError(t, e.d.Destroy(ctx, sb.ID()))
	_, err = pol.Refresh(ctx)
	assert.ErrorIs(t, err, sandbox.ErrNotFound, "a sandbox whose claim is gone is not brought back")
}
