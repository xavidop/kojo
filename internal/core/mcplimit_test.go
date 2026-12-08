package core_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// namesLocalSkill is local-tools with the server in its own front matter.
const namesLocalSkill = `---
name: local-tools
description: Use a local MCP server.
tools: [read_file]
mcp: [local]
---

Use the local server's tools.
`

// callsLocalRecording is a subagent that calls the server's tool whether it
// was offered or not.
const callsLocalRecording = `
- purpose: subagent:local-tools
  turns:
    - tool_calls:
        - { name: local__env, input: { name: TOKEN } }
    - text: "Done."
`

// localHosts are the egress of the command server of commandServerRepo; its
// credential is for the first.
var localHosts = []string{"api.example.com", "registry.example.com"}

// commandServerRepo is a harness on the repository repoID, holding files
// besides the adder's, whose org settings/mcp runs test/fakeagent's MCP
// server, named local, as a command server kept to the skills listed, with
// the credential local-key in its env as TOKEN. The driver records every
// policy and command of the session's sandboxes.
func commandServerRepo(t *testing.T, listed []string, files map[string]string) (*harness, *watchedModels, *sequenced) {
	t.Helper()
	for _, tool := range []string{"sh", "mkfifo", "cat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the MCP pipes need %s on the host: this test did not run", tool)
		}
	}
	bin := fakeagent(t)
	all := map[string]string{"README.md": "The adder.\n"}
	for name, content := range files {
		all[name] = content
	}
	f, _ := newForgeWith(t, all)
	h := newHarness(t, callsLocalRecording, map[string]forge.Forge{"forgejo": f}, nil)
	mw := watch(h)
	enableRepo(t, h, config.RepoEntry{})
	h.engine.NamedCredentials = map[string]config.NamedCredential{"local-key": {Value: "local-key-SECRET-42"}}
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"local": localServer(bin, listed)}}, "test", "")
	require.NoError(t, err)
	seq := &sequenced{Driver: h.driver}
	h.engine.Driver = seq
	return h, mw, seq
}

// localServer is commandServerRepo's server entry, kept to the skills
// listed.
func localServer(bin string, listed []string) config.MCPServer {
	return config.MCPServer{Command: []string{bin, "mcp-server"},
		Env:    map[string]config.MCPEnv{"TOKEN": {Credential: "local-key", Hosts: localHosts[:1]}},
		Egress: localHosts, Tools: []string{"*"}, Skills: listed}
}

// submitLocalOnRepo runs the local-tools skill on repoID for a trusted
// person and returns the session, which succeeded.
func submitLocalOnRepo(t *testing.T, h *harness) string {
	t.Helper()
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Repo: repoID,
		Skill: "local-tools", Text: "Use it.", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()
	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	return ses.ID
}

// assertServerStarted checks a session whose skill had commandServerRepo's
// server: the sandbox knew the credential from its creation, the server
// started with it, and its hosts joined the allowlist.
func assertServerStarted(t *testing.T, h *harness, mw *watchedModels, seq *sequenced) {
	t.Helper()
	reqs := mw.requests("subagent:local-tools")
	require.Len(t, reqs, 2)
	assert.Contains(t, toolNames(reqs[0]), "local__env")
	assert.Equal(t, 1, startedWithCredential(h))
	events := seq.list()
	require.NotEmpty(t, events)
	require.NotNil(t, events[0].policy, "a sandbox's first event is its creation")
	assert.GreaterOrEqual(t, credentialIndex(*events[0].policy, "local-key"), 0, "the sandbox knows the credential from its creation")
	widened := false
	for _, e := range events {
		widened = widened || e.policy != nil && len(e.policy.EgressAllow) > 0 && containsAll(e.policy.EgressAllow, localHosts)
	}
	assert.True(t, widened, "the server's hosts joined the allowlist while it ran")
}

// assertNothingOfTheServer checks a session whose skill was refused
// commandServerRepo's server: no policy of its sandboxes, from their
// creation on, holds the server's credential or one of its hosts, the
// server never starts, no tool of it is offered, and the call made anyway
// is answered with why.
func assertNothingOfTheServer(t *testing.T, h *harness, mw *watchedModels, seq *sequenced, why string) {
	t.Helper()
	reqs := mw.requests("subagent:local-tools")
	require.Len(t, reqs, 2)
	for _, name := range toolNames(reqs[0]) {
		assert.False(t, strings.HasPrefix(name, "local__"), "%s is offered", name)
	}
	assert.Contains(t, toolResult(reqs[1], "local__env"), why, "the call made anyway is answered with the reason")
	events := seq.list()
	require.NotEmpty(t, events)
	policies := 0
	for _, e := range events {
		if e.policy == nil {
			assert.NotContains(t, e.exec, "mcp-server", "the server never starts")
			continue
		}
		policies++
		assert.Equal(t, -1, credentialIndex(*e.policy, "local-key"), "a policy holds the server's credential")
		for _, host := range localHosts {
			assert.NotContains(t, e.policy.EgressAllow, host, "a policy holds the server's host")
		}
		for _, c := range e.policy.Credentials {
			for _, host := range localHosts {
				assert.NotContains(t, c.Hosts, host, "a credential is routed to the server's host")
			}
		}
	}
	assert.Positive(t, policies, "the sandbox's creation was recorded")
	assert.Zero(t, startedWithCredential(h))
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		found := false
		for _, h := range have {
			found = found || h == w
		}
		if !found {
			return false
		}
	}
	return true
}

// A command server runs in the session's sandbox, so giving it to a skill
// means putting its credential and its hosts into the sandbox's policy. A
// skill the server's skills list leaves out gets none of that, whatever its
// front matter names: the sandbox is created without the credential, the
// hosts never join the allowlist, and the server never starts.
func TestARefusedCommandServerBringsNoCredentialOrEgress(t *testing.T) {
	skill := map[string]string{"SKILL.md": namesLocalSkill, "goals.yaml": "max_attempts: 1\n"}

	t.Run("a listed skill has the server", func(t *testing.T) {
		h, mw, seq := commandServerRepo(t, []string{"local-tools"}, nil)
		h.putSkill("local-tools", skill)
		submitLocalOnRepo(t, h)
		assertServerStarted(t, h, mw, seq)
	})

	t.Run("a skill the list leaves out has nothing of it", func(t *testing.T) {
		// The list names no skill of the session: a sandbox is created with
		// the credentials of every skill its session may run (sbx fixes
		// the routes then), a listed one's included.
		h, mw, seq := commandServerRepo(t, []string{"kept-for-another"}, nil)
		h.putSkill("local-tools", skill)
		id := submitLocalOnRepo(t, h)
		assertNothingOfTheServer(t, h, mw, seq, "its skills list in settings/mcp does not name local-tools")
		list := toolSteps(h, id, "mcp tools")
		require.Len(t, list, 1)
		assert.Contains(t, string(list[0].Output), "local: not available: its skills list in settings/mcp does not name local-tools")
	})
}
