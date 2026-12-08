package sbx

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

func TestCreateIssuesTheDocumentedCommands(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	ctx := context.Background()

	sb, err := d.Create(ctx, testSpec())
	require.NoError(t, err)
	id := sb.ID()
	assert.Regexp(t, `^kojo-[0-9a-f]{16}$`, id)

	// 1. One `sbx create` from the generated kit directory, mountless.
	creates := f.commands("create")
	require.Len(t, creates, 1)
	kitDir := creates[0].Args[len(creates[0].Args)-1]
	assert.Equal(t, []string{"--no-input", "create", "--name", id, "--no-progress", kitDir}, creates[0].Args)
	assert.True(t, filepath.IsAbs(kitDir))
	assert.FileExists(t, filepath.Join(kitDir, filepath.Base(kitDir)+".yaml"))
	assert.FileExists(t, filepath.Join(kitDir, filepath.Base(kitDir)+".dockerfile"))

	// 2. One sandbox-scoped secret per credential host, value on stdin.
	secrets := f.commands("secret set")
	require.Len(t, secrets, 2)
	assert.Equal(t, []string{"secret", "set", "kojo-github-github-com", "--sandbox", id, "--force"}, secrets[0].Args)
	assert.Equal(t, []string{"secret", "set", "kojo-github-api-github-com", "--sandbox", id, "--force"}, secrets[1].Args)
	assert.Equal(t, secretValue, secrets[0].Stdin)
	assert.Equal(t, secretValue, secrets[1].Stdin)

	// 3. A no-op exec proves commands run.
	execs := f.commands("exec")
	require.Len(t, execs, 1)
	assert.Equal(t, []string{id, "--", "true"}, execs[0].Args[len(execs[0].Args)-3:])

	// The approval sbx would ask a person for is already in its file.
	bindings, err := os.ReadFile(d.bindingsFile)
	require.NoError(t, err)
	assert.Contains(t, string(bindings), "kojo-github-api-github-com")

	// The secret is in no command line and in no file kōjō wrote.
	f.mu.Lock()
	for _, c := range f.calls {
		assert.NotContains(t, c.String(), "ghs_REAL_SECRET_VALUE")
	}
	f.mu.Unlock()
	require.NoError(t, filepath.WalkDir(filepath.Dir(d.kitsDir), func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		assert.NotContains(t, string(data), "ghs_REAL_SECRET_VALUE", path)
		return err
	}))

	// State survives for another process.
	st, found, err := d.states.load(id)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "01JSESSION", st.SessionID)
	assert.Equal(t, "/workspace", st.Workspace)
	assert.Equal(t, []string{"github"}, st.Credentials)
	assert.Equal(t, []string{"kojo-github-api-github-com", "kojo-github-github-com"}, st.Secrets)
	assert.WithinDuration(t, time.Now().Add(time.Hour), st.ExpiresAt, time.Minute)
}

func TestCreateBoundsTheKitByMaxResources(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	d.maxResources = sandbox.Resources{CPU: "2", Memory: "4Gi"}
	_, err := d.Create(context.Background(), testSpec())
	require.NoError(t, err)

	creates := f.commands("create")
	require.Len(t, creates, 1)
	kitDir := creates[0].Args[len(creates[0].Args)-1]
	descriptor, err := os.ReadFile(filepath.Join(kitDir, filepath.Base(kitDir)+".yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(descriptor), "cpu: 2\n      memory: 4096m\n", "the kit asks for 4 CPUs and 8Gi; the sandbox gets the cap")

	_, err = New(Options{KitsDir: t.TempDir(), BindingsFile: t.TempDir() + "/b.yaml", Runner: f, MaxResources: sandbox.Resources{CPU: "lots"}})
	require.ErrorContains(t, err, `max resources: cpu "lots"`)
}

func TestCreateCleansUpWhenAStepFails(t *testing.T) {
	for _, step := range []string{"create", "policy deny", "secret set"} {
		t.Run(step, func(t *testing.T) {
			f := newFake()
			f.fail = map[string]int{step: 1}
			d := newTestDriver(t, f)
			d.creds = readOnlyTestCreds(func(string) bool { return true })

			_, err := d.Create(context.Background(), testSpec())
			require.Error(t, err)
			assert.ErrorContains(t, err, "simulated failure")
			assert.NotContains(t, err.Error(), "ghs_REAL_SECRET_VALUE")

			require.Len(t, f.commands("rm --force"), 1, "the half-created sandbox is removed")
			states, err := d.states.list()
			require.NoError(t, err)
			assert.Empty(t, states)
		})
	}
}

func TestCreateNeedsACredentialSource(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	d.creds = nil
	_, err := d.Create(context.Background(), testSpec())
	assert.ErrorContains(t, err, "no credential source")
	assert.Empty(t, f.commands("create"))

	spec := testSpec()
	spec.Policy.Credentials = nil
	_, err = d.Create(context.Background(), spec)
	assert.NoError(t, err, "a policy without credentials needs no source")
}

func TestGetAndDestroy(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	ctx := context.Background()

	sb, err := d.Create(ctx, testSpec())
	require.NoError(t, err)

	got, err := d.Get(ctx, sb.ID())
	require.NoError(t, err)
	assert.Equal(t, sb.ID(), got.ID())

	// Another process sharing the kits directory finds it too.
	other, err := New(Options{KitsDir: d.kitsDir, BindingsFile: d.bindingsFile, Runner: f})
	require.NoError(t, err)
	_, err = other.Get(ctx, sb.ID())
	require.NoError(t, err)

	f.reset()
	require.NoError(t, d.Destroy(ctx, sb.ID()))
	rm := f.commands("rm")
	require.Len(t, rm, 1)
	assert.Equal(t, []string{"--no-input", "rm", "--force", sb.ID()}, rm[0].Args)
	_, found, err := d.states.load(sb.ID())
	require.NoError(t, err)
	assert.False(t, found)

	_, err = d.Get(ctx, sb.ID())
	assert.ErrorIs(t, err, sandbox.ErrNotFound)
	assert.ErrorIs(t, d.Destroy(ctx, sb.ID()), sandbox.ErrNotFound)

	// A sandbox a person made with sbx is not kōjō's to touch.
	f.sandboxes = append(f.sandboxes, "claude-myproject")
	_, err = d.Get(ctx, "claude-myproject")
	assert.ErrorIs(t, err, sandbox.ErrNotFound)
	assert.ErrorIs(t, d.Destroy(ctx, "claude-myproject"), sandbox.ErrNotFound)
	assert.Contains(t, f.sandboxes, "claude-myproject")
}

func TestExec(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	ctx := context.Background()
	sb, err := d.Create(ctx, testSpec())
	require.NoError(t, err)

	var gotStdin string
	f.exec = func(_ context.Context, cmd Command, argv []string) (int, error) {
		if cmd.Stdin != nil {
			b, _ := io.ReadAll(cmd.Stdin)
			gotStdin = string(b)
		}
		_, _ = io.WriteString(cmd.Stdout, "out:"+strings.Join(argv, " "))
		_, _ = io.WriteString(cmd.Stderr, "warning")
		return 3, nil
	}
	f.reset()

	var streamedOut, streamedErr bytes.Buffer
	res, err := sb.Exec(ctx, sandbox.ExecRequest{
		Command: []string{"go", "test", "-run", "TestX", "./..."},
		Dir:     "/workspace/pkg",
		Env:     map[string]string{"GOFLAGS": "-mod=mod", "CI": "false"},
		Stdin:   strings.NewReader("input"),
		Stdout:  &streamedOut,
		Stderr:  &streamedErr,
	})
	require.NoError(t, err, "a non-zero exit is a result")
	assert.Equal(t, 3, res.ExitCode)
	assert.False(t, res.TimedOut)
	assert.Equal(t, "out:go test -run TestX ./...", res.Stdout)
	assert.Equal(t, "warning", res.Stderr)
	assert.Equal(t, res.Stdout, streamedOut.String())
	assert.Equal(t, res.Stderr, streamedErr.String())
	assert.Equal(t, "input", gotStdin)

	execs := f.commands("exec")
	require.Len(t, execs, 1)
	args := execs[0].Args
	marker := args[slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "KOJO_EXEC_ID=") })]
	assert.Equal(t, []string{
		"--no-input", "exec", "--no-progress", "-i", "-w", "/workspace/pkg",
		"-e", "CI=false", // the request wins over the spec's environment
		"-e", "GOFLAGS=-mod=mod",
		"-e", "KOJO_CRED_GITHUB=kojo-placeholder-github",
		"-e", marker,
		sb.ID(), "--", "go", "test", "-run", "TestX", "./...",
	}, args)

	// Defaults: workspace directory, the spec's environment, a script under
	// sh, no -i without stdin.
	f.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "make test | tail"})
	require.NoError(t, err)
	args = f.commands("exec")[0].Args
	assert.NotContains(t, args, "-i")
	assert.Equal(t, "/workspace", args[slices.Index(args, "-w")+1])
	assert.Contains(t, args, "CI=true")
	assert.Equal(t, []string{"--", "sh", "-lc", "make test | tail"}, args[len(args)-4:])

	// A relative directory is relative to the workspace.
	f.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"ls"}, Dir: "pkg/sub"})
	require.NoError(t, err)
	args = f.commands("exec")[0].Args
	assert.Equal(t, "/workspace/pkg/sub", args[slices.Index(args, "-w")+1])

	_, err = sb.Exec(ctx, sandbox.ExecRequest{})
	assert.ErrorContains(t, err, "needs a command or a script")
}

func TestExecCapsOutput(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	sb, err := d.Create(context.Background(), sandbox.SandboxSpec{})
	require.NoError(t, err)

	f.exec = func(_ context.Context, cmd Command, _ []string) (int, error) {
		for range 100 {
			_, _ = cmd.Stdout.Write(bytes.Repeat([]byte("x"), 100))
		}
		return 0, nil
	}
	var streamed bytes.Buffer
	res, err := sb.Exec(context.Background(), sandbox.ExecRequest{Command: []string{"yes"}, MaxOutput: 1000, Stdout: &streamed})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(res.Stdout), 1000)
	assert.Contains(t, res.Stdout, "bytes dropped")
	assert.Equal(t, 10000, streamed.Len(), "the stream is not capped")
}

func TestExecTimeoutKillsTheCommandInTheSandbox(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	sb, err := d.Create(context.Background(), sandbox.SandboxSpec{})
	require.NoError(t, err)

	f.exec = func(ctx context.Context, cmd Command, argv []string) (int, error) {
		if argv[0] == "sleep" {
			_, _ = io.WriteString(cmd.Stdout, "started\n")
			<-ctx.Done() // the CLI dies with its context, as a real one does
			return -1, ctx.Err()
		}
		return 0, nil
	}
	f.reset()

	res, err := sb.Exec(context.Background(), sandbox.ExecRequest{Command: []string{"sleep", "600"}, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	assert.Equal(t, 124, res.ExitCode)
	assert.True(t, res.TimedOut)
	assert.Equal(t, "started\n", res.Stdout, "output before the timeout is kept")
	assert.GreaterOrEqual(t, res.Duration, 50*time.Millisecond)

	execs := f.commands("exec")
	require.Len(t, execs, 2, "the command, then the kill")
	marker := ""
	for _, a := range execs[0].Args {
		if v, ok := strings.CutPrefix(a, "KOJO_EXEC_ID="); ok {
			marker = v
		}
	}
	require.NotEmpty(t, marker)
	kill := execs[1].Args
	assert.Equal(t, []string{sb.ID(), "--", "sh", "-c", killScript, "kojo-kill", marker}, kill[len(kill)-7:])

	// A cancelled caller gets its context error, and the command is killed
	// all the same.
	f.reset()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	assert.ErrorIs(t, err, context.Canceled)
	assert.Len(t, f.commands("exec"), 2)
}

func TestExecReportsAVanishedSandbox(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	sb, err := d.Create(context.Background(), sandbox.SandboxSpec{})
	require.NoError(t, err)

	f.exec = func(_ context.Context, cmd Command, _ []string) (int, error) {
		_, _ = io.WriteString(cmd.Stderr, "ERROR: could not start exec session\n")
		return 125, nil
	}
	_, err = sb.Exec(context.Background(), sandbox.ExecRequest{Command: []string{"true"}})
	require.Error(t, err)
	assert.NotErrorIs(t, err, sandbox.ErrNotFound)
	assert.ErrorContains(t, err, "could not start exec session")

	f.sandboxes = nil // removed behind the driver's back
	_, err = sb.Exec(context.Background(), sandbox.ExecRequest{Command: []string{"true"}})
	assert.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestCopyInAndOut(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	ctx := context.Background()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{})
	require.NoError(t, err)

	archive := tarOf(t, map[string]string{"a.txt": "alpha", "dir/b.txt": "beta"})
	var received []byte
	missing := false
	f.exec = func(_ context.Context, cmd Command, argv []string) (int, error) {
		switch argv[0] {
		case "sh": // copy in
			received, _ = io.ReadAll(cmd.Stdin)
		case "test":
			if missing {
				return 1, nil
			}
		case "tar": // copy out
			_, _ = cmd.Stdout.Write(archive)
		}
		return 0, nil
	}
	f.reset()

	require.NoError(t, sb.CopyIn(ctx, "/workspace/src", bytes.NewReader(archive)))
	assert.Equal(t, archive, received)
	in := f.commands("exec")[0].Args
	assert.Contains(t, in, "-i")
	assert.Equal(t, []string{sb.ID(), "--", "sh", "-c", copyInScript, "kojo-copy", "/workspace/src"}, in[len(in)-7:])

	// A relative destination is relative to the workspace.
	f.reset()
	require.NoError(t, sb.CopyIn(ctx, "sub", bytes.NewReader(archive)))
	in = f.commands("exec")[0].Args
	assert.Equal(t, "/workspace/sub", in[len(in)-1])

	f.reset()
	rc, err := sb.CopyOut(ctx, "/workspace/src/")
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, archive, got)
	out := f.commands("exec")
	require.Len(t, out, 2)
	assert.Equal(t, []string{"--", "test", "-e", "/workspace/src"}, out[0].Args[len(out[0].Args)-4:])
	assert.Equal(t, []string{"--", "tar", "-cf", "-", "-C", "/workspace", "--", "src"}, out[1].Args[len(out[1].Args)-8:])

	missing = true
	_, err = sb.CopyOut(ctx, "/workspace/nope")
	assert.ErrorContains(t, err, "no such file or directory")
	missing = false

	// tar failing in the sandbox surfaces as an error, not as a short
	// archive.
	f.exec = func(_ context.Context, cmd Command, argv []string) (int, error) {
		if argv[0] == "test" {
			return 0, nil
		}
		_, _ = io.WriteString(cmd.Stderr, "tar: disk full\n")
		return 2, nil
	}
	assert.ErrorContains(t, sb.CopyIn(ctx, "/workspace", bytes.NewReader(archive)), "tar exited 2: tar: disk full")
	rc, err = sb.CopyOut(ctx, "/workspace/src")
	require.NoError(t, err)
	_, err = io.ReadAll(rc)
	assert.ErrorContains(t, err, "tar exited 2")
	_ = rc.Close()
}

func TestApplyPolicy(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	ctx := context.Background()
	sb, err := d.Create(ctx, testSpec())
	require.NoError(t, err)
	id := sb.ID()
	github := sandbox.CredentialRef{Name: "github", Hosts: []string{"github.com", "api.github.com"}}

	// The same policy again only refreshes the credential values.
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, testSpec().Policy))
	assert.Empty(t, f.commands("policy"))
	secrets := f.commands("secret set")
	require.Len(t, secrets, 2)
	assert.Equal(t, secretValue, secrets[0].Stdin)

	// A host the kit does not have is allowed for this sandbox; a kit host
	// the policy dropped is denied for it.
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{
		EgressAllow: []string{"proxy.golang.org", "github.com", "pypi.org", "files.pythonhosted.org"},
		Credentials: []sandbox.CredentialRef{github},
	}))
	policy := f.commands("policy")
	require.Len(t, policy, 2)
	assert.Equal(t, []string{"--no-input", "policy", "allow", "network", "--sandbox", id, "files.pythonhosted.org,pypi.org"}, policy[0].Args)
	assert.Equal(t, []string{"--no-input", "policy", "deny", "network", "--sandbox", id, "sum.golang.org"}, policy[1].Args)

	// Going back removes those rules instead of stacking new ones.
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, testSpec().Policy))
	policy = f.commands("policy")
	require.Len(t, policy, 2)
	assert.Equal(t, []string{"--no-input", "policy", "rm", "network", "--sandbox", id, "--resource", "files.pythonhosted.org,pypi.org", "--force"}, policy[0].Args)
	assert.Equal(t, []string{"--no-input", "policy", "rm", "network", "--sandbox", id, "--resource", "sum.golang.org", "--force"}, policy[1].Args)

	// Dropping a credential removes its stored secrets, denies its hosts and
	// takes the placeholder out of the environment.
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{EgressAllow: []string{"proxy.golang.org", "sum.golang.org", "github.com"}}))
	rm := f.commands("secret rm")
	require.Len(t, rm, 2)
	assert.Equal(t, []string{"--no-input", "secret", "rm", "kojo-github-api-github-com", "--sandbox", id, "-f"}, rm[0].Args)
	deny := f.commands("policy deny")
	require.Len(t, deny, 1)
	assert.Equal(t, "api.github.com", deny[0].Args[len(deny[0].Args)-1])
	f.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"env"}})
	require.NoError(t, err)
	assert.NotContains(t, strings.Join(f.commands("exec")[0].Args, " "), "KOJO_CRED_GITHUB")

	// sbx fixes credential routes at creation.
	err = sb.ApplyPolicy(ctx, sandbox.Policy{Credentials: []sandbox.CredentialRef{{Name: "npm", Hosts: []string{"registry.npmjs.org"}}}})
	assert.ErrorContains(t, err, "needs a new sandbox")
	assert.ErrorIs(t, err, sandbox.ErrCredentialFixed, "a caller can tell it from a failure that may pass")

	err = sb.ApplyPolicy(ctx, sandbox.Policy{EgressAllow: []string{"*"}})
	assert.ErrorContains(t, err, "invalid host")
}

// readOnlyTestCreds resolves like testCreds and marks a credential read-only
// when readOnly says so, as every forge adapter does for its clone
// credential, and a read-only credential's host as serving git unless its
// name starts with "api." (api.github.com serves only the API).
func readOnlyTestCreds(readOnly func(name string) bool) sandbox.CredentialSource {
	return sandbox.CredentialSourceFunc(func(ctx context.Context, sessionID string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		out, err := testCreds.Resolve(ctx, sessionID, ref)
		for i := range out {
			out[i].ReadOnly = readOnly(ref.Name)
			out[i].GitFetch = out[i].ReadOnly && !strings.HasPrefix(out[i].Host, "api.")
		}
		return out, err
	})
}

// callIndex is the position of the first (or last) recorded command whose
// first words match prefix, or -1.
func callIndex(f *fakeSBX, prefix string, last bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := -1
	for i, c := range f.calls {
		if strings.HasPrefix(strings.TrimPrefix(c.String(), noInput+" "), prefix) {
			if !last {
				return i
			}
			found = i
		}
	}
	return found
}

func TestCreateAddsReadOnlyRules(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	d.creds = readOnlyTestCreds(func(name string) bool { return name == "github" })
	spec := testSpec()
	spec.Policy.Credentials = append(spec.Policy.Credentials, sandbox.CredentialRef{Name: "npm", Hosts: []string{"registry.npmjs.org"}})
	sb, err := d.Create(context.Background(), spec)
	require.NoError(t, err)
	id := sb.ID()
	api, git := readOnlyRules(false), readOnlyRules(true)

	// Every rule, for each host of the read-only credential, in order: the
	// API host's one rule, then the git host's.
	denies := f.commands("policy deny")
	require.Len(t, denies, len(api)+len(git))
	st, found, err := d.states.load(id)
	require.NoError(t, err)
	require.True(t, found)
	next := 0
	for _, h := range []struct {
		host  string
		rules []httpRule
	}{{"api.github.com", api}, {"github.com", git}} {
		for _, r := range h.rules {
			assert.Equal(t, policyDenyHTTPArgs(id, h.host, r), denies[next].Args)
			next++
		}
		assert.Len(t, f.rulesOf(id, h.host), len(h.rules))
		assert.Len(t, st.ReadOnly[h.host], len(h.rules), "the state names every rule of %s", h.host)
		assert.Equal(t, rulesFingerprint(h.rules), st.ReadOnlyRules[h.host], "and the rule set they come from")
	}
	assert.Equal(t, []string{"POST,PUT,PATCH,DELETE"}, []string{f.rulesOf(id, "api.github.com")[0].Method}, "every write is refused on the API host")
	assert.Empty(t, f.rulesOf(id, "registry.npmjs.org"), "a credential that may write gets no rules")
	assert.NotContains(t, st.ReadOnly, "registry.npmjs.org")

	// The rules are in place before the credential is stored, so it is never
	// set on a write, and before the first command runs.
	assert.Less(t, callIndex(f, "policy deny", true), callIndex(f, "secret set", false))
	assert.Less(t, callIndex(f, "policy deny", true), callIndex(f, "exec", false))
}

func TestApplyPolicyReadOnlyRules(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	readOnly := true
	d.creds = readOnlyTestCreds(func(name string) bool { return name == "github" && readOnly })
	ctx := context.Background()
	sb, err := d.Create(ctx, testSpec())
	require.NoError(t, err)
	id := sb.ID()
	n := len(readOnlyRules(true)) + len(readOnlyRules(false))
	hosts := []string{"api.github.com", "github.com"}
	count := func(host string) int { return len(readOnlyRules(host == "github.com")) }
	stateNow := func() state {
		t.Helper()
		st, _, err := d.states.load(id)
		require.NoError(t, err)
		return st
	}
	removedIDs := func() []string {
		var out []string
		for _, c := range f.commands("policy rm network --sandbox " + id + " --id") {
			out = append(out, c.Args[slices.Index(c.Args, "--id")+1])
		}
		return out
	}

	// The same policy again adds nothing.
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, testSpec().Policy))
	assert.Empty(t, f.commands("policy"))

	// Withdrawing the credential removes each of its rules by ID, once its
	// secret is gone.
	before := stateNow().ReadOnly
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{EgressAllow: testSpec().Policy.EgressAllow}))
	assert.ElementsMatch(t, append(slices.Clone(before["api.github.com"]), before["github.com"]...), removedIDs())
	for _, h := range hosts {
		assert.Empty(t, f.rulesOf(id, h))
	}
	assert.Empty(t, stateNow().ReadOnly)
	assert.Less(t, callIndex(f, "secret rm", true), callIndex(f, "policy rm network --sandbox "+id+" --id", false))

	// Back, as a later skill of the session would ask: the rules return
	// before the secret does.
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, testSpec().Policy))
	assert.Len(t, f.commands("policy deny network --sandbox "+id+" --method"), n)
	assert.Less(t, callIndex(f, "policy deny", true), callIndex(f, "secret set", false))
	for _, h := range hosts {
		assert.Len(t, f.rulesOf(id, h), count(h))
	}

	// A credential that is no longer read-only loses its rules.
	readOnly = false
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, testSpec().Policy))
	assert.Len(t, removedIDs(), n)
	assert.Empty(t, f.commands("policy deny"))
	assert.Empty(t, stateNow().ReadOnly)
	assert.Empty(t, stateNow().ReadOnlyRules)

	// A failure halfway through leaves the rules it added named in the
	// state; the next call adds only the missing ones.
	readOnly = true
	f.failHTTPDenyAt = f.httpDenies + 3
	require.ErrorContains(t, sb.ApplyPolicy(ctx, testSpec().Policy), "simulated failure")
	assert.Len(t, stateNow().ReadOnly["api.github.com"], 1)
	assert.Len(t, stateNow().ReadOnly["github.com"], 1)
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, testSpec().Policy))
	assert.Len(t, f.commands("policy deny"), n-2)
	assert.Empty(t, removedIDs())
	for _, h := range hosts {
		assert.Len(t, f.rulesOf(id, h), count(h))
		assert.Len(t, stateNow().ReadOnly[h], count(h))
	}

	// The sandbox's rules go with it.
	require.NoError(t, d.Destroy(ctx, id))
	for _, h := range hosts {
		assert.Empty(t, f.rulesOf(id, h))
	}
}

// A sandbox whose rules were made from another rule set (an earlier
// release, or a host that changed kind) gets the current rules first, then
// loses the old ones, so its host is never without rules.
func TestReadOnlyRulesAreRebuiltWhenTheyChange(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	gitHost := true
	d.creds = sandbox.CredentialSourceFunc(func(ctx context.Context, sessionID string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		out, err := testCreds.Resolve(ctx, sessionID, ref)
		for i := range out {
			out[i].ReadOnly = true
			out[i].GitFetch = out[i].Host == "github.com" && gitHost
		}
		return out, err
	})
	ctx := context.Background()
	sb, err := d.Create(ctx, testSpec())
	require.NoError(t, err)
	id := sb.ID()
	stateNow := func() state {
		t.Helper()
		st, _, err := d.states.load(id)
		require.NoError(t, err)
		return st
	}
	removed := func() []string {
		var out []string
		for _, c := range f.commands("policy rm network --sandbox " + id + " --id") {
			out = append(out, c.Args[slices.Index(c.Args, "--id")+1])
		}
		return out
	}
	git := readOnlyRules(true)

	// A state from a release with other rules for github.com.
	old := stateNow()
	oldIDs := slices.Clone(old.ReadOnly["github.com"])
	old.ReadOnlyRules["github.com"] = "an-older-set"
	require.NoError(t, d.states.save(old))

	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, testSpec().Policy))
	assert.Len(t, f.commands("policy deny network --sandbox "+id+" --method"), len(git), "the current rules of github.com")
	assert.ElementsMatch(t, oldIDs, removed(), "then the old ones go")
	assert.Less(t, callIndex(f, "policy deny", true), callIndex(f, "policy rm network --sandbox "+id+" --id", false))
	st := stateNow()
	assert.Len(t, st.ReadOnly["github.com"], len(git))
	assert.Empty(t, st.ReadOnlyRetired)
	assert.Equal(t, rulesFingerprint(git), st.ReadOnlyRules["github.com"])
	assert.Len(t, f.rulesOf(id, "github.com"), len(git))
	assert.Len(t, f.rulesOf(id, "api.github.com"), 1, "the API host's rules were current")

	// A failure while the old rules come out leaves them named, and the
	// next call removes them.
	gitHost = false
	f.reset()
	f.failRemoveAt = 2
	require.ErrorContains(t, sb.ApplyPolicy(ctx, testSpec().Policy), "simulated failure")
	assert.Len(t, stateNow().ReadOnlyRetired["github.com"], len(git)-1)
	f.reset()
	require.NoError(t, sb.ApplyPolicy(ctx, testSpec().Policy))
	assert.Empty(t, f.commands("policy deny"), "the new rule went in before")
	assert.Len(t, removed(), len(git)-1)
	st = stateNow()
	assert.Empty(t, st.ReadOnlyRetired)
	assert.Len(t, st.ReadOnly["github.com"], 1, "github.com serves only an API now")
	assert.Len(t, f.rulesOf(id, "github.com"), 1)
}

func TestHealth(t *testing.T) {
	ctx := context.Background()

	t.Run("usable", func(t *testing.T) {
		f := newFake()
		h, err := newTestDriver(t, f).Health(ctx)
		require.NoError(t, err)
		assert.Equal(t, sandbox.IsolationMicroVM, h.Isolation)
		assert.Equal(t, "0.55.0", h.Version)
		assert.True(t, h.Docker)
		assert.True(t, h.EgressEnforced)
		assert.Equal(t, []string{"--no-input", "policy", "check", "network", egressProbeHost}, f.commands("policy check")[0].Args)
		assert.Equal(t, []string{"version"}, f.commands("version")[0].Args)
	})

	t.Run("allow-all preset", func(t *testing.T) {
		f := newFake()
		f.policyCheckCode, f.policyCheckOut = 0, "Allowed\n"
		h, err := newTestDriver(t, f).Health(ctx)
		require.NoError(t, err)
		assert.False(t, h.EgressEnforced)
		assert.Contains(t, h.Detail, "sbx policy init deny-all")
	})

	t.Run("policy not initialised", func(t *testing.T) {
		f := newFake()
		f.policyCheckCode, f.policyCheckOut = 1, ""
		h, err := newTestDriver(t, f).Health(ctx)
		require.NoError(t, err)
		assert.False(t, h.EgressEnforced, "no verdict is not a deny")
		assert.Contains(t, h.Detail, "could not be checked")
	})

	t.Run("no hardware virtualization", func(t *testing.T) {
		d := newTestDriver(t, newFake())
		d.virt = func() error { return errors.New("/dev/kvm is not usable") }
		_, err := d.Health(ctx)
		assert.ErrorIs(t, err, sandbox.ErrUnavailable)
		assert.ErrorContains(t, err, "no hardware virtualization: /dev/kvm is not usable")
	})

	t.Run("sbx too old", func(t *testing.T) {
		f := newFake()
		f.version = "sbx version 0.44.2\n"
		_, err := newTestDriver(t, f).Health(ctx)
		assert.ErrorIs(t, err, sandbox.ErrUnavailable)
		assert.ErrorContains(t, err, "0.44.2 is older than 0.48.0")
	})

	t.Run("no binary", func(t *testing.T) {
		d, err := New(Options{Binary: filepath.Join(t.TempDir(), "sbx"), KitsDir: t.TempDir(), BindingsFile: filepath.Join(t.TempDir(), "c.yaml")})
		require.NoError(t, err)
		_, err = d.Health(ctx)
		assert.ErrorIs(t, err, sandbox.ErrUnavailable)
		assert.ErrorContains(t, err, "binary not found")
	})
}

func TestReap(t *testing.T) {
	f := newFake()
	d := newTestDriver(t, f)
	ctx := context.Background()
	now := time.Now()
	d.now = func() time.Time { return now }

	short := testSpec()
	short.TTL = time.Minute
	expired, err := d.Create(ctx, short)
	require.NoError(t, err)
	long := testSpec()
	long.Policy.EgressAllow = []string{"example.com"} // another kit
	kept, err := d.Create(ctx, long)
	require.NoError(t, err)
	forever, err := d.Create(ctx, sandbox.SandboxSpec{Skill: "no-ttl"})
	require.NoError(t, err)

	reaped, err := d.Reap(ctx)
	require.NoError(t, err)
	assert.Empty(t, reaped)

	// Two minutes later the first one is past its TTL. Its kit directory is
	// old enough to go once a day has passed.
	now = now.Add(2 * time.Minute)
	reaped, err = d.Reap(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{expired.ID()}, reaped)
	assert.ElementsMatch(t, []string{kept.ID(), forever.ID()}, f.sandboxes)

	kits := func() int {
		entries, err := os.ReadDir(d.kitsDir)
		require.NoError(t, err)
		n := 0
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "kojo-") {
				n++
			}
		}
		return n
	}
	assert.Equal(t, 3, kits())

	// sbx keeps a template image per built kit, under two names. They go
	// with their kit; nobody else's template is touched.
	entries, err := os.ReadDir(d.kitsDir)
	require.NoError(t, err)
	const src, assembled = "docker.io/library/sbx-kit-src", "docker.io/library/sandbox-kit-assembled"
	keep := []template{
		{ID: "sha256:f0", Repository: src, Tag: "someone-elses-kit-0123456789ab"},
		{ID: "sha256:f0", Repository: assembled, Tag: "f0f0f0f0f0f0f0f0"},
		{ID: "sha256:f1", Repository: "docker.io/acme/kojo-default", Tag: "latest"},
	}
	f.templates = slices.Clone(keep)
	for i, e := range entries {
		if !strings.HasPrefix(e.Name(), "kojo-") {
			continue
		}
		id := fmt.Sprintf("sha256:%02d", i)
		built := []template{
			{ID: id, Repository: src, Tag: e.Name() + "-0123456789ab"},
			{ID: id, Repository: assembled, Tag: fmt.Sprintf("%016d", i)},
		}
		f.templates = append(f.templates, built...)
		if strings.HasPrefix(e.Name(), "kojo-no-ttl-") {
			keep = append(keep, built...)
		}
	}
	require.Len(t, keep, 5)

	now = now.Add(25 * time.Hour)
	reaped, err = d.Reap(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{kept.ID()}, reaped, "the hour-long TTL has passed too")
	assert.Equal(t, 1, kits(), "only the kit of the sandbox without a TTL is in use")
	assert.Equal(t, []string{forever.ID()}, f.sandboxes)
	assert.ElementsMatch(t, keep, f.templates, "both names of the two removed kits' images are gone, the others are not")
}

func TestLoopbackGitEnv(t *testing.T) {
	assert.Nil(t, loopbackGitEnv([]string{"github.com", "localhost.example.com", "*.npmjs.org"}, 2), "nothing to rewrite without a loopback host")
	assert.Equal(t, map[string]string{
		"GIT_CONFIG_COUNT":   "6",
		"GIT_CONFIG_KEY_0":   "url.http://host.docker.internal:3000/.insteadOf",
		"GIT_CONFIG_VALUE_0": "http://localhost:3000/",
		"GIT_CONFIG_KEY_1":   "url.https://host.docker.internal:3000/.insteadOf",
		"GIT_CONFIG_VALUE_1": "https://localhost:3000/",
		// Without a port: the default port and any other.
		"GIT_CONFIG_KEY_2":   "url.http://host.docker.internal/.insteadOf",
		"GIT_CONFIG_VALUE_2": "http://127.0.0.1/",
		"GIT_CONFIG_KEY_3":   "url.http://host.docker.internal:.insteadOf",
		"GIT_CONFIG_VALUE_3": "http://127.0.0.1:",
		"GIT_CONFIG_KEY_4":   "url.https://host.docker.internal/.insteadOf",
		"GIT_CONFIG_VALUE_4": "https://127.0.0.1/",
		"GIT_CONFIG_KEY_5":   "url.https://host.docker.internal:.insteadOf",
		"GIT_CONFIG_VALUE_5": "https://127.0.0.1:",
	}, loopbackGitEnv([]string{"github.com", "localhost:3000", "127.0.0.1"}, 0))

	// Exec passes it for the hosts allowed right now, after the git
	// configuration a request brings itself.
	ctx := context.Background()
	f := newFake()
	d := newTestDriver(t, f)
	sb, err := d.Create(ctx, sandbox.SandboxSpec{Skill: "dev", Policy: sandbox.Policy{EgressAllow: []string{"localhost:3000"}}})
	require.NoError(t, err)
	f.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"git", "fetch"}})
	require.NoError(t, err)
	line := f.commands("exec")[0].String()
	assert.Contains(t, line, "-e GIT_CONFIG_KEY_0=url.http://host.docker.internal:3000/.insteadOf")
	assert.Contains(t, line, "-e GIT_CONFIG_VALUE_0=http://localhost:3000/")

	f.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"git", "fetch"}, Env: map[string]string{
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "safe.directory", "GIT_CONFIG_VALUE_0": "*",
	}})
	require.NoError(t, err)
	line = f.commands("exec")[0].String()
	assert.Contains(t, line, "-e GIT_CONFIG_COUNT=3")
	assert.Contains(t, line, "-e GIT_CONFIG_KEY_0=safe.directory")
	assert.Contains(t, line, "-e GIT_CONFIG_KEY_1=url.http://host.docker.internal:3000/.insteadOf")

	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{}))
	f.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"git", "fetch"}})
	require.NoError(t, err)
	assert.NotContains(t, f.commands("exec")[0].String(), "insteadOf", "a host that was taken away is not rewritten")
}

func TestCommandLines(t *testing.T) {
	hosts := []string{"a.example.com", "*.b.example.com"}
	tests := []struct {
		name string
		got  []string
		want string
	}{
		{"version", versionArgs(), "version"},
		{"list", listArgs(), "--no-input ls -q"},
		{"create", createArgs("kojo-1", "/kits/kojo-x"), "--no-input create --name kojo-1 --no-progress /kits/kojo-x"},
		{"remove", removeArgs("kojo-1"), "--no-input rm --force kojo-1"},
		{"exec", execArgs("kojo-1", execOptions{}, []string{"ls", "-la"}), "--no-input exec --no-progress kojo-1 -- ls -la"},
		{"exec with everything", execArgs("kojo-1", execOptions{Dir: "/w", Stdin: true, Env: map[string]string{"B": "2", "A": "1"}}, []string{"cat"}), "--no-input exec --no-progress -i -w /w -e A=1 -e B=2 kojo-1 -- cat"},
		{"secret set", secretSetArgs("kojo-1", "kojo-github-github-com"), "secret set kojo-github-github-com --sandbox kojo-1 --force"},
		{"secret rm", secretRemoveArgs("kojo-1", "kojo-github-github-com"), "--no-input secret rm kojo-github-github-com --sandbox kojo-1 -f"},
		{"policy allow", policyAllowArgs("kojo-1", hosts), "--no-input policy allow network --sandbox kojo-1 a.example.com,*.b.example.com"},
		{"policy deny", policyDenyArgs("kojo-1", hosts), "--no-input policy deny network --sandbox kojo-1 a.example.com,*.b.example.com"},
		{"policy rm", policyRemoveArgs("kojo-1", hosts), "--no-input policy rm network --sandbox kojo-1 --resource a.example.com,*.b.example.com --force"},
		{"policy deny http", policyDenyHTTPArgs("kojo-1", "git.example.com", httpRule{Methods: []string{"POST"}, Path: "/**/api/**"}), "--no-input policy deny network --sandbox kojo-1 --method POST --path /**/api/** git.example.com"},
		{"policy deny http, any path", policyDenyHTTPArgs("kojo-1", "git.example.com", httpRule{Methods: []string{"PUT", "PATCH", "DELETE"}}), "--no-input policy deny network --sandbox kojo-1 --method PUT,PATCH,DELETE git.example.com"},
		{"policy rm rule", policyRemoveRuleArgs("kojo-1", "2d3c1f0e-4a73-4e05-bc9d-f2f9a4b50d67"), "--no-input policy rm network --sandbox kojo-1 --id 2d3c1f0e-4a73-4e05-bc9d-f2f9a4b50d67 --force"},
		{"policy check", policyCheckArgs("probe.invalid"), "--no-input policy check network probe.invalid"},
		{"template ls", templateListArgs(), "--no-input template ls --json"},
		{"template rm", templateRemoveArgs("docker.io/library/sbx-kit-src:kojo-x-0123456789ab"), "--no-input template rm --force docker.io/library/sbx-kit-src:kojo-x-0123456789ab"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, strings.Join(tt.got, " "))
		})
	}
}

func TestAssumptions(t *testing.T) {
	assert.Equal(t, "0.55.0", parseVersion("Client Version: v0.55.0 (abc123)\nDaemon: v0.54.1"))
	assert.Empty(t, parseVersion("unknown"))

	assert.True(t, versionLess("0.47.9", "0.48.0"))
	assert.True(t, versionLess("0.9.0", "0.48.0"))
	assert.False(t, versionLess("0.48.0", "0.48.0"))
	assert.False(t, versionLess("1.0", "0.48.0"))

	denied, ok := policyDenied(1, "Denied\n")
	assert.True(t, denied && ok)
	denied, ok = policyDenied(0, "Allowed\n")
	assert.True(t, !denied && ok)
	_, ok = policyDenied(1, "ERROR: daemon not running")
	assert.False(t, ok)
	_, ok = policyDenied(125, "")
	assert.False(t, ok)

	assert.Equal(t, "KOJO_CRED_GITHUB", placeholderEnv("github"))
	assert.Equal(t, "KOJO_CRED_NPM_REGISTRY_2", placeholderEnv("npm-registry.2"))

	id, err := addedRuleID("Added rule 2D3C1F0E-4a73-4e05-bc9d-f2f9a4b50d67 to policy local (sandbox kojo-1)\n")
	require.NoError(t, err)
	assert.Equal(t, "2D3C1F0E-4a73-4e05-bc9d-f2f9a4b50d67", id)
	_, err = addedRuleID("Rule added\n")
	assert.ErrorContains(t, err, "rule ID")
	_, err = addedRuleID("Added rule 2d3c1f0e-4a73-4e05-bc9d-f2f9a4b50d67\nAdded rule 3d3c1f0e-4a73-4e05-bc9d-f2f9a4b50d67\n")
	assert.ErrorContains(t, err, "rule ID")

	assert.True(t, validID("kojo-0123456789abcdef"))
	for _, id := range []string{"", "claude-project", "kojo-", "kojo-../../x", "kojo-ABC12345"} {
		assert.False(t, validID(id), id)
	}
}

func TestCapture(t *testing.T) {
	c := newCapture(100, nil)
	_, _ = c.Write([]byte("short"))
	assert.Equal(t, "short", c.String())

	c = newCapture(200, nil)
	for i := range 50 {
		_, _ = c.Write(bytes.Repeat([]byte{byte('a' + i%26)}, 10))
	}
	got := c.String()
	assert.LessOrEqual(t, len(got), 200)
	assert.True(t, strings.HasPrefix(got, "aaaaaaaaaabbbbbbbbbb"), "the start is kept")
	assert.True(t, strings.HasSuffix(got, "xxxxxxxxxx"), "the end is kept")
	assert.Contains(t, got, "bytes dropped")

	// Exactly at the limit nothing is dropped.
	c = newCapture(10, nil)
	_, _ = c.Write([]byte("0123456789"))
	assert.Equal(t, "0123456789", c.String())
	_, _ = c.Write([]byte("ab"))
	assert.Equal(t, "0123456789"[:5]+"789ab", c.String(), "too small for a marker")
}

// TestExecRunner runs the real Runner against a shell script standing in for
// the sbx binary.
func TestExecRunner(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	script := filepath.Join(t.TempDir(), "sbx")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
case "$1" in
  echo) shift; echo "args:$*"; cat; echo "to stderr" >&2; exit 7 ;;
  sleep) exec sleep 60 ;;
esac
`), 0o755))
	r := NewExecRunner(script)

	var out, errOut bytes.Buffer
	code, err := r.Run(context.Background(), Command{Args: []string{"echo", "a", "b c"}, Stdin: strings.NewReader("from stdin\n"), Stdout: &out, Stderr: &errOut})
	require.NoError(t, err)
	assert.Equal(t, 7, code)
	assert.Equal(t, "args:a b c\nfrom stdin\n", out.String())
	assert.Equal(t, "to stderr\n", errOut.String())

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = r.Run(ctx, Command{Args: []string{"sleep"}})
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 10*time.Second, "the CLI is killed with its context")

	_, err = NewExecRunner(filepath.Join(t.TempDir(), "missing")).Run(context.Background(), Command{Args: []string{"version"}})
	assert.ErrorIs(t, err, sandbox.ErrUnavailable)
}

func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for name, body := range files {
		require.NoError(t, w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}))
		_, err := w.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// What sbx 0.55.0 really prints while nobody is signed in to Docker.
const notSignedInOutput = "error: not signed in to Docker\n  try: sbx login\n"

// What sbx 0.55.0 prints once signed in, until `sbx policy init` has run.
const policyUninitializedOutput = "error: global network policy has not been initialized\n  try: sbx policy init <allow-all|balanced|deny-all>\n"

func TestPolicyUninitialized(t *testing.T) {
	f := newFake()
	f.policyCheckCode, f.policyCheckOut = 1, policyUninitializedOutput
	_, err := newTestDriver(t, f).Health(context.Background())
	require.ErrorIs(t, err, sandbox.ErrUnavailable, "sbx creates no sandbox before the preset is chosen")
	assert.Contains(t, err.Error(), "sbx policy init deny-all")

	assert.True(t, policyUninitialized(policyUninitializedOutput))
	assert.False(t, policyUninitialized(notSignedInOutput))
	assert.False(t, policyUninitialized("Denied by policy\n"))
}

func TestNotSignedIn(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.policyCheckCode, f.policyCheckOut = 1, notSignedInOutput
	_, err := newTestDriver(t, f).Health(ctx)
	require.ErrorIs(t, err, sandbox.ErrUnavailable, "a host that is not signed in cannot run sandboxes")
	assert.Contains(t, err.Error(), "sbx login")
	assert.Contains(t, err.Error(), "0.55.0")

	assert.True(t, notSignedIn(notSignedInOutput))
	assert.False(t, notSignedIn("Denied by policy\n"))
	assert.Equal(t, "not signed in to Docker; try: sbx login", cliMessage(notSignedInOutput), "the error and its hint are both kept")
	assert.Empty(t, cliMessage("\n  \n"))
	assert.Equal(t, "0.55.0", parseVersion("sbx version v0.55.0 4e3a1998da25c1634f14e4c6ddc6ccefc9904449 (build 46438929366.1)\n"),
		"the real `sbx version` line")
}
