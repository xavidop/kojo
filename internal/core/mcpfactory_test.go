package core_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// notCovered is why a skill from a repository's .factory does not get a
// server whose skills list is the organization's.
const notCovered = "its skills list in the organization's settings/mcp does not cover a skill from the repository's .factory"

// factorySkill puts a skill named read-linear, with that SKILL.md, into a
// repository's .factory directory.
func factorySkill(skillMD string) map[string]string {
	return map[string]string{
		".factory/skills/read-linear/SKILL.md":   skillMD,
		".factory/skills/read-linear/goals.yaml": "max_attempts: 1\n",
	}
}

// The resolver takes a repository's skills before the organization's, so a
// skill in a repository's .factory directory can take any name, one an
// admin put on an organization's server's skills list included. Whoever can
// change the repository's default branch writes that skill, its
// instructions and its tools. So an organization's list does not cover a
// .factory skill, whatever its name: only "*" does, or a server with no
// list that the skill names, or an entry in the repository's own
// settings/mcp, which an admin writes. A skill of that name written in
// kōjō (the dashboard's, for the organization or for the repository) is
// covered by name.
func TestAnOrganizationsListDoesNotCoverARepositorysFactorySkill(t *testing.T) {
	both := map[string]string{"SKILL.md": readLinearSkill, "goals.yaml": "max_attempts: 1\n"}
	cases := []struct {
		name    string
		files   map[string]string // the repository's .factory
		org     map[string]string // the organization's dashboard skill read-linear
		repo    map[string]string // the repository's dashboard skill read-linear
		orgList []string          // the skills list of the organization's entry
		own     []string          // the list of the repository's own entry, when it has one
		given   bool
	}{
		{name: "a .factory skill takes a listed name", files: factorySkill(readLinearSkill), orgList: []string{"read-linear"}},
		{name: "a .factory skill takes a listed name and names the server", files: factorySkill(namesLinearSkill), orgList: []string{"read-linear"}},
		{name: "a .factory skill shadows the organization's listed skill", files: factorySkill(readLinearSkill), org: both, orgList: []string{"read-linear"}},
		{name: "a .factory skill names a server kept to other skills", files: factorySkill(namesLinearSkill), orgList: []string{"triage"}},
		{name: "the organization's skill of that name", org: both, orgList: []string{"read-linear"}, given: true},
		{name: "the repository's dashboard skill of that name", repo: both, orgList: []string{"read-linear"}, given: true},
		{name: "the repository's own entry names the .factory skill", files: factorySkill(readLinearSkill), orgList: []string{"triage"},
			own: []string{"read-linear"}, given: true},
		{name: "no list, and the .factory skill names the server", files: factorySkill(namesLinearSkill), given: true},
		{name: "a star is every skill, a .factory one included", files: factorySkill(readLinearSkill), orgList: []string{"*"}, given: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			l := newLinearServer(t)
			files := map[string]string{"README.md": "The adder.\n"}
			for name, content := range c.files {
				files[name] = content
			}
			f, _ := newForgeWith(t, files)
			h := newHarness(t, getIssueRecordings, map[string]forge.Forge{"forgejo": f}, nil)
			mw := watch(h)
			enableRepo(t, h, config.RepoEntry{})
			h.engine.NamedCredentials = map[string]config.NamedCredential{"linear": {Value: linearSecret}}
			h.engine.MCPDial = l.dial
			entry := func(list []string) config.MCPSettings {
				return config.MCPSettings{Servers: map[string]config.MCPServer{
					"linear": {URL: l.srv.URL, Credential: "linear", Tools: []string{"get_issue"}, Skills: list}}}
			}
			_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, entry(c.orgList), "test", "")
			require.NoError(t, err)
			if c.own != nil {
				_, err := h.cfg.Put(ctx, store.RepoScope(repoID), config.ObjMCP, entry(c.own), "test", "")
				require.NoError(t, err)
			}
			if c.org != nil {
				h.putSkill("read-linear", c.org)
			}
			if c.repo != nil {
				_, err := h.cfg.Put(ctx, store.RepoScope(repoID), config.ObjSkillPrefix+"read-linear", config.SkillFiles{Files: c.repo}, "test", "")
				require.NoError(t, err)
			}

			ses, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: repoID,
				Skill: "read-linear", Text: "What is issue 7 about?", Actor: store.Actor{ID: "ana", Trusted: true}})
			require.NoError(t, err)
			h.drain()
			got := h.session(ses.ID)
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

			list := toolSteps(h, ses.ID, "mcp tools")
			require.Len(t, list, 1)
			if c.given {
				reqs := mw.requests("subagent:read-linear")
				require.Len(t, reqs, 2)
				assert.Contains(t, toolNames(reqs[0]), "linear__get_issue")
				assert.Equal(t, 1, l.called("get_issue"))
				assert.NotContains(t, string(list[0].Output), "not available")
				return
			}
			assertNotOffered(t, h, mw, l, ses.ID)
			var out struct {
				Offered []string `json:"offered"`
				Notes   []string `json:"notes"`
			}
			require.NoError(t, json.Unmarshal(list[0].Output, &out))
			assert.Empty(t, out.Offered)
			assert.Equal(t, []string{"linear: not available: " + notCovered}, out.Notes, "the listing says why, in fixed words")
			reqs := mw.requests("subagent:read-linear")
			require.Len(t, reqs, 2)
			assert.Contains(t, toolResult(reqs[1], "linear__get_issue"), notCovered, "the call made anyway is answered with the reason")
		})
	}
}

// The same for a command server, which runs in the session's sandbox: a
// .factory skill that takes a name on the organization's list brings
// neither the server's credential nor its hosts into the sandbox's policy,
// from the sandbox's creation on, and the server never starts. The
// organization's skill of that name has all three.
func TestAFactorySkillBringsNothingOfAnOrganizationsCommandServer(t *testing.T) {
	skill := map[string]string{"SKILL.md": readFilesLocalSkill, "goals.yaml": "max_attempts: 1\n"}
	inFactory := map[string]string{
		".factory/skills/local-tools/SKILL.md":   readFilesLocalSkill,
		".factory/skills/local-tools/goals.yaml": "max_attempts: 1\n",
	}

	t.Run("the organization's skill of the listed name", func(t *testing.T) {
		h, mw, seq := commandServerRepo(t, []string{"local-tools"}, nil)
		h.putSkill("local-tools", skill)
		submitLocalOnRepo(t, h)
		assertServerStarted(t, h, mw, seq)
	})

	t.Run("a .factory skill that takes the listed name", func(t *testing.T) {
		h, mw, seq := commandServerRepo(t, []string{"local-tools"}, inFactory)
		id := submitLocalOnRepo(t, h)
		assertNothingOfTheServer(t, h, mw, seq, notCovered)
		list := toolSteps(h, id, "mcp tools")
		require.Len(t, list, 1)
		assert.Contains(t, string(list[0].Output), "local: not available: "+notCovered)
	})

	t.Run("a .factory skill that shadows the organization's listed skill", func(t *testing.T) {
		h, mw, seq := commandServerRepo(t, []string{"local-tools"}, inFactory)
		h.putSkill("local-tools", skill)
		submitLocalOnRepo(t, h)
		assertNothingOfTheServer(t, h, mw, seq, notCovered)
	})

	t.Run("the repository's own entry names the .factory skill", func(t *testing.T) {
		h, mw, seq := commandServerRepo(t, []string{"kept-for-another"}, inFactory)
		org := h.cfg.Snapshot("").MCP.Servers["local"]
		org.Skills = []string{"local-tools"}
		_, err := h.cfg.Put(context.Background(), store.RepoScope(repoID), config.ObjMCP,
			config.MCPSettings{Servers: map[string]config.MCPServer{"local": org}}, "test", "")
		require.NoError(t, err)
		submitLocalOnRepo(t, h)
		assertServerStarted(t, h, mw, seq)
	})
}
