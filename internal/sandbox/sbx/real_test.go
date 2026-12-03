//go:build integration

package sbx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Hosts the test reaches from a real sandbox. sbx's proxy runs on the host
// and only reaches what the host resolves and trusts, so these are public:
// two plain sites and one that answers with the request headers it received.
const (
	realAllowedHost = "example.net"
	realOtherHost   = "example.org"
	realEchoHost    = "postman-echo.com"
	realEchoURL     = "https://postman-echo.com/headers"
)

// TestRealEgressAndCredentials runs the part of the driver that the
// conformance suite cannot reach on sbx (its upstream is a throwaway server
// the host's proxy would not trust): the kit's allowlist, per-sandbox rules
// and credential injection, against a real sandbox and the public internet.
//
// The credential is a random value made for this run. It is sent to the echo
// host, which is the point: the sandbox must not be able to read it, and the
// request must carry it.
func TestRealEgressAndCredentials(t *testing.T) {
	bin, err := exec.LookPath("sbx")
	if err != nil {
		t.Skip("the sbx CLI is not installed: egress and credential injection were not checked against it")
	}
	raw := make([]byte, 16)
	_, err = rand.Read(raw)
	require.NoError(t, err)
	secret := "Bearer kojo-test-" + hex.EncodeToString(raw)

	creds := sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		var out []sandbox.HostCredential
		for _, h := range ref.Hosts {
			out = append(out, sandbox.HostCredential{Name: ref.Name, Host: h, Header: "Authorization", Value: secret, Placeholder: sandbox.Placeholder(ref.Name)})
		}
		return out, nil
	})
	kitsDir := t.TempDir()
	d, err := New(Options{Binary: bin, KitsDir: kitsDir, Credentials: creds, KitRetention: time.Nanosecond})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	h, err := d.Health(ctx)
	if errors.Is(err, sandbox.ErrUnavailable) {
		t.Skipf("the sbx driver is unavailable on this machine (%v): egress and credential injection were not checked", err)
	}
	require.NoError(t, err)
	if !h.EgressEnforced {
		t.Skipf("sbx does not run the deny-all preset here (%s): the allowlist would prove nothing", h.Detail)
	}

	// sbx's proxy dials from the host. A host that cannot reach these itself
	// would fail every case below for a reason that is not the driver's.
	for _, host := range []string{realAllowedHost, realOtherHost, realEchoHost} {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+host+"/", nil)
		require.NoError(t, err)
		resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
		if err != nil {
			t.Skipf("this machine cannot reach %s (%v): egress and credential injection were not checked", host, err)
		}
		_ = resp.Body.Close()
	}

	echo := sandbox.CredentialRef{Name: "echo", Hosts: []string{realEchoHost}}
	policy := sandbox.Policy{EgressAllow: []string{realAllowedHost}, Credentials: []sandbox.CredentialRef{echo}}
	sb, err := d.Create(ctx, sandbox.SandboxSpec{SessionID: "real-egress", Skill: "real-egress", Policy: policy, TTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer ccancel()
		assert.NoError(t, d.Destroy(cctx, sb.ID()))
		_, err := d.Reap(cctx)
		assert.NoError(t, err)
	})

	sh := func(script string) sandbox.ExecResult {
		t.Helper()
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", script}, Timeout: 2 * time.Minute})
		require.NoError(t, err)
		return res
	}
	// status is the HTTP status curl got, or "000" with curl's error when
	// the request did not get through.
	status := func(host string) string {
		t.Helper()
		res := sh(`curl --silent --show-error --max-time 30 --output /dev/null --write-out '%{http_code}' https://` + host + `/ 2>&1`)
		return strings.TrimSpace(res.Stdout)
	}
	reaches := func(host string) bool { return strings.HasPrefix(status(host), "2") }

	t.Run("the kit's allowlist", func(t *testing.T) {
		assert.True(t, reaches(realAllowedHost), "an allowed host answers: %s", status(realAllowedHost))
		assert.False(t, reaches(realOtherHost), "a host nobody allowed does not: %s", status(realOtherHost))
	})

	t.Run("credential injection", func(t *testing.T) {
		res := sh(`curl --silent --show-error --max-time 30 ` + realEchoURL + ` 2>&1`)
		assert.Contains(t, res.Stdout, secret, "the request left with the credential:\n%s", res.Stdout)

		// The sandbox itself never holds it: not in the environment, not in
		// a file it can read.
		env := sh(`env; cat /proc/1/environ 2>/dev/null | tr '\0' '\n'`)
		assert.NotContains(t, env.Stdout, secret)
		found, err := sb.Exec(ctx, sandbox.ExecRequest{
			Command: []string{"sh", "-c", `grep -rlF -- "$NEEDLE" /etc /home /run /tmp /workspace 2>/dev/null | head -5; true`},
			Env:     map[string]string{"NEEDLE": strings.TrimPrefix(secret, "Bearer ")}, Timeout: 2 * time.Minute,
		})
		require.NoError(t, err)
		assert.Empty(t, strings.TrimSpace(found.Stdout), "no file in the sandbox holds the credential")
	})

	t.Run("per-sandbox rules", func(t *testing.T) {
		// Another host in, the kit's own host out, the credential kept.
		require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{EgressAllow: []string{realOtherHost}, Credentials: []sandbox.CredentialRef{echo}}))
		assert.True(t, reaches(realOtherHost), "a host allowed after creation answers: %s", status(realOtherHost))
		assert.False(t, reaches(realAllowedHost), "a kit host that was withdrawn does not: %s", status(realAllowedHost))

		// The credential withdrawn: its host is no longer allowed either.
		require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{EgressAllow: []string{realOtherHost}}))
		res := sh(`curl --silent --show-error --max-time 30 ` + realEchoURL + ` 2>&1; true`)
		assert.NotContains(t, res.Stdout, secret, "a withdrawn credential is no longer injected:\n%s", res.Stdout)

		// And back, as a later skill of the same session would ask.
		require.NoError(t, sb.ApplyPolicy(ctx, policy))
		assert.True(t, reaches(realAllowedHost), "the kit host is back: %s", status(realAllowedHost))
		assert.False(t, reaches(realOtherHost), "the extra host is gone: %s", status(realOtherHost))
		res = sh(`curl --silent --show-error --max-time 30 ` + realEchoURL + ` 2>&1`)
		assert.Contains(t, res.Stdout, secret, "the credential is injected again:\n%s", res.Stdout)
	})
}
