package doctor_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/store"
)

// A server that signs in with an admin's OAuth login and has no skills
// list, or one that holds "*", gives that account to every skill that
// names it, a repository's .factory skill included. Doctor warns, never
// fails, once per such server: the org's, and an enabled repository's
// whose entry differs from the org's, with the remedy.
func TestDoctorWarnsForALoginWithoutASkillsList(t *testing.T) {
	const api, off = "forgejo/acme/api", "forgejo/acme/off"
	signIn := func(skills ...string) config.MCPServer {
		return config.MCPServer{URL: "https://mcp.tracker.test/mcp", OAuth: &config.MCPOAuth{}, Tools: []string{"*"}, Skills: skills}
	}
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		put := func(scope, obj string, v any) {
			_, err := cfg.Put(ctx, scope, obj, v, "test", "")
			require.NoError(t, err)
		}
		put(store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{api: {Enabled: true}, off: {Enabled: false}}})
		org := map[string]config.MCPServer{
			"tracker": signIn(),                        // no list
			"wiki":    signIn("triage", "*"),           // every skill
			"issues":  signIn("triage"),                // a limit
			"docs":    {URL: "https://docs.test/mcp", Credential: "docs", Tools: []string{"*"}},
			"billing": {URL: "https://billing.test/mcp", OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "billing"}, Tools: []string{"*"}},
		}
		put(store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: org})
		// api's tracker is the org's; its issues has no list; its wiki
		// lists one skill.
		own := map[string]config.MCPServer{"tracker": org["tracker"], "issues": signIn(), "wiki": signIn("triage")}
		put(store.RepoScope(api), config.ObjMCP, config.MCPSettings{Servers: own})
		put(store.RepoScope(off), config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"ghost": signIn()}})
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: &config.Boot{}, Config: cfg})

	var got []string
	for _, c := range r.Checks {
		if strings.HasPrefix(c.Name, "mcp ") && strings.Contains(c.Name, " skills") {
			got = append(got, c.Name)
			assert.Equal(t, doctor.Warn, c.Status, "%s is a warning, never a failure", c.Name)
			assert.Contains(t, c.Detail, "skills list", c.Name)
		}
	}
	assert.Equal(t, []string{"mcp tracker skills", "mcp wiki skills", "mcp issues skills " + api}, got)
	assert.Equal(t, `the MCP server tracker signs in with an admin's OAuth login and has no skills list in settings/mcp, so every skill whose front matter names it acts as that account, a skill from a repository's .factory included: an admin gives the server a skills list that names the skills that need it`,
		detail(r, "mcp tracker skills"))
	assert.Equal(t, `the MCP server wiki signs in with an admin's OAuth login and has "*" in its skills list in settings/mcp, so every skill acts as that account, a skill from a repository's .factory included: an admin gives the server a skills list that names the skills that need it`,
		detail(r, "mcp wiki skills"))
}
