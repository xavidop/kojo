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
