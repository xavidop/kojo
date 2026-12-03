package sbx

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// call is one command the driver issued.
type call struct {
	Args  []string
	Stdin string
}

func (c call) String() string { return strings.Join(c.Args, " ") }

// fakeSBX is a Runner that behaves like the sbx CLI as far as the driver can
// tell: it keeps a list of sandboxes and records every command line.
type fakeSBX struct {
	mu        sync.Mutex
	calls     []call
	sandboxes []string
	// version is what `sbx version` prints.
	version string
	// policyCheck is the exit code and output of `sbx policy check network`.
	policyCheckCode int
	policyCheckOut  string
	// exec, when set, handles `sbx exec` commands. argv is what follows
	// "--".
	exec func(ctx context.Context, cmd Command, argv []string) (int, error)
	// templates are the images `sbx template ls --json` lists.
	templates []template
	// fail maps the first words of a command ("create", "secret set") to
	// the exit code it should fail with.
	fail map[string]int
}

func newFake() *fakeSBX {
	return &fakeSBX{version: "Client: 0.55.0\nDaemon: 0.55.0\n", policyCheckCode: 1, policyCheckOut: "Denied\nReason: no matching allow rule (default deny)\n"}
}

func (f *fakeSBX) Run(ctx context.Context, cmd Command) (int, error) {
	var stdin string
	args := slices.DeleteFunc(slices.Clone(cmd.Args), func(a string) bool { return a == noInput })
	if cmd.Stdin != nil && args[0] != "exec" {
		b, _ := io.ReadAll(cmd.Stdin)
		stdin = string(b)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call{Args: slices.Clone(cmd.Args), Stdin: stdin})
	failCode, failing := f.fail[args[0]]
	if !failing && len(args) > 1 {
		failCode, failing = f.fail[args[0]+" "+args[1]]
	}
	f.mu.Unlock()
	if failing {
		_, _ = fmt.Fprintln(cmd.Stderr, "ERROR: simulated failure")
		return failCode, nil
	}

	switch args[0] {
	case "version":
		_, _ = io.WriteString(cmd.Stdout, f.version)
	case "ls":
		f.mu.Lock()
		for _, name := range f.sandboxes {
			_, _ = fmt.Fprintln(cmd.Stdout, name)
		}
		f.mu.Unlock()
	case "create":
		f.mu.Lock()
		f.sandboxes = append(f.sandboxes, args[2])
		f.mu.Unlock()
	case "rm":
		f.mu.Lock()
		f.sandboxes = slices.DeleteFunc(f.sandboxes, func(s string) bool { return s == args[len(args)-1] })
		f.mu.Unlock()
	case "template":
		f.mu.Lock()
		switch args[1] {
		case "ls":
			_ = json.NewEncoder(cmd.Stdout).Encode(f.templates)
		case "rm":
			f.templates = slices.DeleteFunc(f.templates, func(t template) bool { return t.ref() == args[len(args)-1] })
		}
		f.mu.Unlock()
	case "policy":
		if args[1] == "check" {
			_, _ = io.WriteString(cmd.Stdout, f.policyCheckOut)
			return f.policyCheckCode, nil
		}
	case "exec":
		i := slices.Index(args, "--")
		if f.exec != nil {
			return f.exec(ctx, cmd, args[i+1:])
		}
	}
	return 0, nil
}

// commands returns the recorded command lines whose first words match prefix,
// without the --no-input flag.
func (f *fakeSBX) commands(prefix string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		line := strings.TrimPrefix(c.String(), noInput+" ")
		if strings.HasPrefix(line, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeSBX) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

// secretValue is the credential value the tests resolve to. It must never
// show up in a command line or in a file under the kits directory.
const secretValue = "Bearer ghs_REAL_SECRET_VALUE"

// testCreds resolves every reference to one header value per host.
var testCreds = sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
	var out []sandbox.HostCredential
	for _, h := range ref.Hosts {
		out = append(out, sandbox.HostCredential{
			Name: ref.Name, Host: h, Header: "Authorization", Value: secretValue,
			Placeholder: sandbox.Placeholder(ref.Name),
		})
	}
	return out, nil
})

// newTestDriver returns a driver wired to a fake sbx, with its files in a
// temporary directory.
func newTestDriver(t *testing.T, f *fakeSBX) *Driver {
	t.Helper()
	dir := t.TempDir()
	d, err := New(Options{
		KitsDir:        dir + "/kits",
		BindingsFile:   dir + "/sbx/credentials.yaml",
		Credentials:    testCreds,
		Runner:         f,
		Virtualization: func() error { return nil },
		ReadyTimeout:   10 * time.Second,
	})
	require.NoError(t, err)
	d.killGrace = 50 * time.Millisecond
	return d
}

func testSpec() sandbox.SandboxSpec {
	return sandbox.SandboxSpec{
		SessionID: "01JSESSION",
		Skill:     "fix-bug",
		Image:     "ghcr.io/kojo-dev/toolchain-go:1.25",
		Resources: sandbox.Resources{CPU: "4", Memory: "8Gi", Disk: "40Gi"},
		Policy: sandbox.Policy{
			EgressAllow: []string{"proxy.golang.org", "sum.golang.org", "github.com"},
			Credentials: []sandbox.CredentialRef{{Name: "github", Hosts: []string{"github.com", "api.github.com"}, Scope: "contents:read"}},
		},
		NeedsDocker: true,
		TTL:         time.Hour,
		Env:         map[string]string{"CI": "true"},
	}
}
