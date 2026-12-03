package e2b

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/e2b/e2btest"
)

// The proxy client calls a policy's Refresh when it sends the policy again
// after kojo-proxy restarted: it resolves the credentials anew while the
// service has the sandbox, and says the sandbox is gone once it does not.
func TestPolicyRefresh(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	var n atomic.Int32
	d := r.driver(t, func(o *Options) {
		o.Credentials = sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
			return []sandbox.HostCredential{{Name: ref.Name, Host: "forge.example", Header: "Authorization",
				Value: fmt.Sprintf("Bearer real-secret-%s-%d", ref.Name, n.Add(1)), Placeholder: sandbox.Placeholder(ref.Name)}}, nil
		})
	})
	ctx := ctxT(t)
	s := spec()
	s.Policy = sandbox.Policy{EgressAllow: []string{"forge.example"}, Credentials: []sandbox.CredentialRef{{Name: "github"}}}
	sb, err := d.Create(ctx, s)
	require.NoError(t, err)

	pol, ok := r.proxy.policy(sb.ID())
	require.True(t, ok)
	require.NotNil(t, pol.Refresh)
	creds, err := pol.Refresh(ctx)
	require.NoError(t, err)
	require.Len(t, creds, 1)
	assert.Equal(t, "github", creds[0].Name)
	assert.NotEqual(t, pol.Credentials[0].Value, creds[0].Value, "resolved again, not the value the policy carried")

	r.svc.Kill(sb.ID())
	_, err = pol.Refresh(ctx)
	assert.ErrorIs(t, err, sandbox.ErrNotFound, "a sandbox the service removed is not brought back")
}
