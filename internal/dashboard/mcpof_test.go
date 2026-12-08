package dashboard

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Skills screen says which MCP servers a skill has, by the rule the
// core applies (config.MCPSettings.ForSkill): a server with a skills list
// goes to the skills it names and to no other, so one the skill's front
// matter names without being listed is shown as not listed, and one no
// scope declares as not declared, not as a server the skill has.
func TestTheSkillsScreenShowsAServerTheSkillIsNotListedFor(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: engines.js's mcpOf is not run")
	}
	script := `const servers = {
  org: {
    linear: { url: 'https://l.example.com', tools: ['get_issue'], skills: ['triage'] },
    sentry: { url: 'https://s.example.com', tools: ['*'], skills: ['*'] },
    wiki: { url: 'https://w.example.com', tools: ['search', 'read'] },
    notion: { url: 'https://n.example.com', tools: ['*'], skills: ['fix-bug'] },
    quiet: { url: 'https://q.example.com', tools: ['*'] },
  },
  'repo:forgejo/acme/api': {
    linear: { url: 'https://l2.example.com', tools: ['*'], skills: ['fix-bug'] },
  },
};
globalThis.fetch = async (url) => {
  const scope = new URL(url, 'http://kojo.test').searchParams.get('scope');
  return new Response(JSON.stringify({ revision: { content: { servers: servers[scope] || {} } } }),
    { status: 200, headers: { 'Content-Type': 'application/json' } });
};
const { mcpOf } = await import('./engines.js');
console.log(JSON.stringify([
  await mcpOf('fix-bug', ['linear', 'wiki', 'gone'], ''),
  await mcpOf('fix-bug', ['linear'], 'forgejo/acme/api'),
  await mcpOf('triage', [], ''),
]));`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "web/js"
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	type server struct {
		Name    string   `json:"name"`
		Via     string   `json:"via"`
		Refused bool     `json:"refused"`
		Offered []string `json:"offered"`
	}
	var got [][]server
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(string(out))), &got), string(out))
	require.Len(t, got, 3)
	assert.Equal(t, []server{
		{Name: "linear", Via: "not listed for this skill", Refused: true},
		{Name: "wiki", Via: "named by the skill", Offered: []string{"search", "read"}},
		{Name: "gone", Via: "not declared in settings", Refused: true},
		{Name: "sentry", Via: "settings", Offered: []string{"*"}},
		{Name: "notion", Via: "settings", Offered: []string{"*"}},
	}, got[0], "the org's servers")
	assert.Equal(t, []server{
		{Name: "linear", Via: "settings", Offered: []string{"*"}},
		{Name: "sentry", Via: "settings", Offered: []string{"*"}},
		{Name: "notion", Via: "settings", Offered: []string{"*"}},
	}, got[1], "the repository's server replaces the org's, and lists the skill")
	assert.Equal(t, []server{
		{Name: "linear", Via: "settings", Offered: []string{"get_issue"}},
		{Name: "sentry", Via: "settings", Offered: []string{"*"}},
	}, got[2])
}

// A skill from a repository's .factory is covered by no name on an
// organisation's list (config.MCPSettings.ForSkill), and the Skills screen
// says so: such a server is shown as refused whether the skill names it or
// only has a name the list holds. The repository's own entry covers the
// skill by name, and so do "*" and a server with no list.
func TestTheSkillsScreenShowsAnOrgListDoesNotCoverAFactorySkill(t *testing.T) {
	type server struct {
		Name    string   `json:"name"`
		Via     string   `json:"via"`
		Refused bool     `json:"refused"`
		Offered []string `json:"offered"`
	}
	var got [][]server
	runJS(t, "engines.js's mcpOf", `const servers = {
  org: {
    linear: { url: 'https://l.example.com', tools: ['get_issue'], skills: ['triage'] },
    sentry: { url: 'https://s.example.com', tools: ['*'], skills: ['*'] },
    wiki: { url: 'https://w.example.com', tools: ['search'] },
    notion: { url: 'https://n.example.com', tools: ['*'], skills: ['fix-bug'] },
  },
  'repo:forgejo/acme/api': {
    linear: { url: 'https://l2.example.com', tools: ['*'], skills: ['fix-bug'] },
  },
};
globalThis.fetch = async (url) => {
  const scope = new URL(url, 'http://kojo.test').searchParams.get('scope');
  if (!servers[scope]) return new Response(JSON.stringify({ error: 'no such object' }), { status: 404, headers: { 'Content-Type': 'application/json' } });
  return new Response(JSON.stringify({ revision: { content: { servers: servers[scope] } } }),
    { status: 200, headers: { 'Content-Type': 'application/json' } });
};
const { mcpOf } = await import('./engines.js');
console.log(JSON.stringify([
  await mcpOf('fix-bug', ['wiki'], 'forgejo/acme/api', true),
  await mcpOf('triage', ['notion'], 'forgejo/acme/other', true),
  await mcpOf('triage', ['linear'], 'forgejo/acme/api', true),
  await mcpOf('triage', ['notion'], 'forgejo/acme/other', false),
]));`, &got)
	require.Len(t, got, 4)
	const notCovered = "its list does not cover a .factory skill"
	assert.Equal(t, []server{
		{Name: "wiki", Via: "named by the skill", Offered: []string{"search"}},
		{Name: "linear", Via: "settings", Offered: []string{"*"}},
		{Name: "sentry", Via: "settings", Offered: []string{"*"}},
		{Name: "notion", Via: notCovered, Refused: true},
	}, got[0], "the repository's own entry lists the skill; the organisation's list holds its name and does not cover it")
	assert.Equal(t, []server{
		{Name: "notion", Via: notCovered, Refused: true},
		{Name: "linear", Via: notCovered, Refused: true},
		{Name: "sentry", Via: "settings", Offered: []string{"*"}},
	}, got[1], "a server it names and one whose list holds its name, both the organisation's")
	assert.Equal(t, []server{
		{Name: "linear", Via: "not listed for this skill", Refused: true},
		{Name: "sentry", Via: "settings", Offered: []string{"*"}},
	}, got[2], "the repository's own list leaves it out, as it would any skill")
	assert.Equal(t, []server{
		{Name: "notion", Via: "not listed for this skill", Refused: true},
		{Name: "linear", Via: "settings", Offered: []string{"get_issue"}},
		{Name: "sentry", Via: "settings", Offered: []string{"*"}},
	}, got[3], "a skill written in kōjō is covered by name")
}
