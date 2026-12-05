//go:build integration

package sbx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	secret := realSecret(t)
	d, ctx := realDriver(t, sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		var out []sandbox.HostCredential
		for _, h := range ref.Hosts {
			out = append(out, sandbox.HostCredential{Name: ref.Name, Host: h, Header: "Authorization", Value: secret, Placeholder: sandbox.Placeholder(ref.Name)})
		}
		return out, nil
	}))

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

// realSecret is a random credential value made for one run.
func realSecret(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 16)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	return "Bearer kojo-test-" + hex.EncodeToString(raw)
}

// realDriver returns a driver on the real sbx CLI, or skips the test, saying
// why, when this machine cannot run what it checks.
func realDriver(t *testing.T, creds sandbox.CredentialSource) (*Driver, context.Context) {
	t.Helper()
	bin, err := exec.LookPath("sbx")
	if err != nil {
		t.Skip("the sbx CLI is not installed: egress and credential injection were not checked against it")
	}
	d, err := New(Options{Binary: bin, KitsDir: t.TempDir(), Credentials: creds, KitRetention: time.Nanosecond})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	h, err := d.Health(ctx)
	if errors.Is(err, sandbox.ErrUnavailable) {
		t.Skipf("the sbx driver is unavailable on this machine (%v): egress and credential injection were not checked", err)
	}
	require.NoError(t, err)
	if !h.EgressEnforced {
		t.Skipf("sbx does not run the deny-all preset here (%s): the allowlist would prove nothing", h.Detail)
	}

	// sbx's proxy dials from the host. A host that cannot reach these itself
	// would fail every case for a reason that is not the driver's.
	for _, host := range []string{realAllowedHost, realOtherHost, realEchoHost} {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+host+"/", nil)
		require.NoError(t, err)
		resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
		if err != nil {
			t.Skipf("this machine cannot reach %s (%v): egress and credential injection were not checked", host, err)
		}
		_ = resp.Body.Close()
	}
	return d, ctx
}

// localForge is a forge on this machine over plain HTTP, as the dev stack's
// Forgejo is: sbx's policy calls it localhost:PORT, a sandbox reaches it as
// host.docker.internal:PORT. It records the requests that reach it, and the
// Authorization header of each.
type localForge struct {
	host  string
	port  int
	mu    sync.Mutex
	seen  []string
	auths []string
}

func newLocalForge(t *testing.T) *localForge {
	t.Helper()
	f := &localForge{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r.Method+" "+r.URL.Path)
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	f.port = srv.Listener.Addr().(*net.TCPAddr).Port
	f.host = fmt.Sprintf("localhost:%d", f.port)
	return f
}

func (f *localForge) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.seen)
}

func (f *localForge) authorizations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.auths)
}

// TestRealReadOnlyCredential checks the read-only rules (readOnlyRules)
// against a real sbx. On a git host (realOtherHost here) git's ref
// discovery and fetch get through, with or without ".git", and sbx's proxy
// refuses everything else with its own 403, API reads included, matching
// the path it has decoded and cleaned. Every rule is exercised by its
// sample. On an API-only host (the echo host here) a read-only credential
// is set on reads and every write is refused. Two forges on this machine
// stand for a git host and an API-only host over HTTP.
func TestRealReadOnlyCredential(t *testing.T) {
	secret := realSecret(t)
	gitLocal, apiLocal := newLocalForge(t), newLocalForge(t)
	gitHost := realOtherHost
	d, ctx := realDriver(t, sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		var out []sandbox.HostCredential
		for _, h := range ref.Hosts {
			out = append(out, sandbox.HostCredential{
				Name: ref.Name, Host: h, Header: "Authorization", Value: secret, Placeholder: sandbox.Placeholder(ref.Name),
				ReadOnly: true, GitFetch: h == gitHost || h == gitLocal.host,
			})
		}
		return out, nil
	}))

	forge := sandbox.CredentialRef{Name: "forge", Hosts: []string{realEchoHost, gitHost, gitLocal.host, apiLocal.host}}
	policy := sandbox.Policy{EgressAllow: []string{realEchoHost, gitHost}, Credentials: []sandbox.CredentialRef{forge}}
	start := time.Now()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{SessionID: "real-read-only", Skill: "real-read-only", Policy: policy, TTL: time.Hour})
	require.NoError(t, err)
	t.Logf("sandbox with %d read-only rules created in %s", 2*len(readOnlyRules(true))+2*len(readOnlyRules(false)), time.Since(start).Round(time.Second))
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer ccancel()
		assert.NoError(t, d.Destroy(cctx, sb.ID()))
		// sbx removes the sandbox's rules with it.
		out, err := exec.CommandContext(cctx, d.binary, "policy", "ls", "--json").CombinedOutput()
		assert.NoError(t, err, "%s", out)
		assert.NotContains(t, string(out), sb.ID(), "no rule of the destroyed sandbox is left")
		_, err = d.Reap(cctx)
		assert.NoError(t, err)
	})

	// requestTo sends one request from the sandbox to host (with a small
	// JSON body unless it is a GET) and returns the status and the body.
	// The path goes out as written (--path-as-is), so sbx sees "//", "."
	// and ".." segments. A HEAD goes out with --head: with -X HEAD curl
	// waits for the body the Content-Length announces, until it times out.
	requestTo := func(host, method, path string) (int, string) {
		t.Helper()
		env := map[string]string{"METHOD": method, "HOST": host, "URLPATH": path}
		switch method {
		case http.MethodGet:
		case http.MethodHead:
			env["HEADONLY"] = "1"
		default:
			env["BODY"] = "{}"
		}
		res, err := sb.Exec(ctx, sandbox.ExecRequest{
			Command: []string{"sh", "-c", `curl --silent --show-error --path-as-is --max-time 30 ${HEADONLY:+--head} ${HEADONLY:--X "$METHOD"} -H 'Content-Type: application/json' ${BODY:+--data "$BODY"} --write-out '\n%{http_code}' "https://$HOST$URLPATH" 2>&1`},
			Env:     env, Timeout: 2 * time.Minute,
		})
		require.NoError(t, err)
		out := strings.TrimRight(res.Stdout, "\n")
		i := strings.LastIndex(out, "\n")
		code, err := strconv.Atoi(out[i+1:])
		require.NoError(t, err, "curl printed no status: %s", out)
		return code, out[:max(i, 0)]
	}
	request := func(method, path string) (int, string) { return requestTo(gitHost, method, path) }
	echo := func(method, path string) (int, string) { return requestTo(realEchoHost, method, path) }
	refusedOn := func(host, method, path string) {
		t.Helper()
		code, body := requestTo(host, method, path)
		assert.Equal(t, http.StatusForbidden, code, "%s %s %s: %s", host, method, path, body)
		if method != http.MethodHead { // a HEAD answer has no body to read
			assert.Contains(t, body, "Blocked by local rule", "%s %s %s", host, method, path)
		}
		assert.NotContains(t, body, secret)
	}
	refused := func(method, path string) { t.Helper(); refusedOn(gitHost, method, path) }
	through := func(method, path string) {
		t.Helper()
		code, body := request(method, path)
		assert.NotEqual(t, http.StatusForbidden, code, "%s %s reaches the upstream: %s", method, path, body)
		assert.NotContains(t, body, "Blocked by local rule", "%s %s", method, path)
	}

	t.Run("reads on an API-only host carry the credential", func(t *testing.T) {
		code, body := echo(http.MethodGet, "/get")
		assert.Equal(t, http.StatusOK, code, body)
		assert.Contains(t, body, secret, "the read left with the credential")
		refusedOn(realEchoHost, "POST", "/post")
		refusedOn(realEchoHost, "DELETE", "/delete")
	})

	t.Run("on a git host, reads other than git's are refused", func(t *testing.T) {
		refused("GET", "/get")
		refused("GET", "/api/v4/projects/1/variables")
		refused("GET", "/api/v4/projects/1")
		refused("GET", "/api/v1/repos/o/r/actions/variables")
		refused("GET", "/api/graphql")
		refused("GET", "/acme/api.git/HEAD")
		refused("HEAD", "/acme/api.git/info/refs?service=git-upload-pack")
		refused("OPTIONS", "/acme/api.git/info/refs?service=git-upload-pack")
		refused("GET", "/info/refs?service=git-upload-pack")
	})

	t.Run("writes are refused", func(t *testing.T) {
		refused("POST", "/post")
		refused("PUT", "/put")
		refused("PATCH", "/patch")
		refused("DELETE", "/delete")
		refused("POST", "/api/v4/projects/1/repository/files/git-upload-pack")
		refused("POST", "/api/v1/repos/o/r/contents/x.git/git-upload-pack")
		refused("POST", "/!api/2.0/repositories/ws/git-upload-pack")
		refused("POST", "/org/repo.git/git-receive-pack")
		refused("POST", "/org/repo.git/info/lfs/objects/batch")
	})

	t.Run("registry tokens are refused", func(t *testing.T) {
		refused("GET", "/jwt/auth?service=container_registry&scope=repository:acme/api:push")
		refused("GET", "/v2/token?scope=repository:acme/api:push")
	})

	t.Run("each rule blocks its sample", func(t *testing.T) {
		for _, s := range readOnlySamples {
			refused(s.method, s.path)
		}
	})

	t.Run("sbx decodes and cleans the path first", func(t *testing.T) {
		refused("POST", "/post/")                        // a trailing slash
		refused("POST", "/post//")                       //
		refused("POST", "/api//v4/x/git-upload-pack")    // a double slash
		refused("POST", "//api/v4/x/git-upload-pack")    //
		refused("POST", "/api/./v4/x/git-upload-pack")   // a "." segment
		refused("POST", "/%61pi/v4/x/git-upload-pack")   // an escaped "api"
		refused("GET", "/jwt/%61uth")                    //
		for _, method := range []string{"POST", "GET"} { // a ".." segment, refused before any rule
			code, body := request(method, "/org/x/../repo.git/git-upload-pack")
			assert.Equal(t, http.StatusForbidden, code, "%s with ..: %s", method, body)
			assert.Contains(t, body, "invalid authorization request", "%s with ..", method)
			assert.NotContains(t, body, secret)
		}
	})

	t.Run("git's fetch gets through", func(t *testing.T) {
		through("GET", "/org/repo.git/info/refs?service=git-upload-pack")
		through("GET", "/group/sub/p.git/info/refs?service=git-upload-pack")
		through("GET", "/org/repo/info/refs?service=git-upload-pack")
		through("POST", "/org/repo.git/git-upload-pack")
		through("POST", "/group/sub/p.git/git-upload-pack")
		through("POST", "/org/repo/git-upload-pack")           // without .git
		through("POST", "/acme/api/users.git/git-upload-pack") // a subgroup named api
	})

	t.Run("forges on this machine over HTTP", func(t *testing.T) {
		send := func(f *localForge, method, path string) string {
			t.Helper()
			res, err := sb.Exec(ctx, sandbox.ExecRequest{
				Command: []string{"sh", "-c", `curl --silent --show-error --max-time 30 -X "$METHOD" --data x --write-out '\n%{http_code}' "http://` + hostFromSandbox + `:$PORT$URLPATH" 2>&1`},
				Env:     map[string]string{"METHOD": method, "PORT": strconv.Itoa(f.port), "URLPATH": path},
				Timeout: 2 * time.Minute,
			})
			require.NoError(t, err)
			return res.Stdout
		}
		send(gitLocal, "GET", "/org/repo.git/info/refs?service=git-upload-pack")
		send(gitLocal, "POST", "/org/repo/git-upload-pack")
		assert.Contains(t, send(gitLocal, "POST", "/org/repo.git/git-receive-pack"), "Blocked by local rule", "a push is refused")
		assert.Contains(t, send(gitLocal, "POST", "/api/v1/repos/org/repo/contents/x"), "Blocked by local rule", "a writing API call is refused")
		assert.Contains(t, send(gitLocal, "GET", "/api/v1/repos/org/repo/actions/variables"), "Blocked by local rule", "an API read is refused")
		assert.Equal(t, []string{
			"GET /org/repo.git/info/refs",
			"POST /org/repo/git-upload-pack",
		}, gitLocal.requests(), "git's fetch reaches the git host, nothing else reaches it")
		// sbx 0.55.0 sets no credential whose inject domain is
		// localhost:PORT on these requests (measured 2026-12-05), so whether
		// git's fetch carried it is reported, not asserted. Nothing else
		// reached the host to carry it.
		for i, a := range gitLocal.authorizations() {
			t.Logf("git's fetch %d over HTTP carried the credential: %t", i, a == secret)
		}

		send(apiLocal, "GET", "/2.0/repositories/ws/repo")
		assert.Contains(t, send(apiLocal, "POST", "/2.0/repositories/ws/git-upload-pack"), "Blocked by local rule", "every POST is refused on an API host")
		assert.Contains(t, send(apiLocal, "PUT", "/2.0/x"), "Blocked by local rule")
		assert.Equal(t, []string{"GET /2.0/repositories/ws/repo"}, apiLocal.requests(), "only the read reaches the API host")
	})

	t.Run("withdrawn and back", func(t *testing.T) {
		// Without the credential its rules go, and a write reaches the host
		// (with nothing to carry).
		require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{EgressAllow: []string{realEchoHost, gitHost}}))
		code, body := echo("POST", "/post")
		assert.Equal(t, http.StatusOK, code, "the rules were removed: %s", body)
		assert.NotContains(t, body, secret)
		code, body = request("GET", "/get")
		assert.NotEqual(t, http.StatusForbidden, code, "the git host's rules were removed: %s", body)

		require.NoError(t, sb.ApplyPolicy(ctx, policy))
		refusedOn(realEchoHost, "POST", "/post")
		refused("GET", "/get")
		code, body = echo(http.MethodGet, "/get")
		assert.Equal(t, http.StatusOK, code, body)
		assert.Contains(t, body, secret, "the credential is back on reads")
	})
}
