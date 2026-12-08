package config_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	builtin "github.com/xavidop/kojo/skills"
)

// objectsPage is the docs page of the runtime config objects. Its examples
// are `kojo config export` documents, and this file checks every one of
// them the way `kojo config apply` would.
const objectsPage = "../../site/src/pages/docs/manage/objects.md"

var yamlBlock = regexp.MustCompile("(?ms)^```yaml\n(.*?)^```$")

// pageExample is one object of one example document on the page.
type pageExample struct {
	scope, object string
	value         any // what DecodeObject returned
}

// objectsPageExamples reads every ```yaml block of the page as a config
// export, applies it to an empty store and returns its objects decoded.
func objectsPageExamples(t *testing.T) []pageExample {
	t.Helper()
	raw, err := os.ReadFile(objectsPage)
	require.NoError(t, err)
	blocks := yamlBlock.FindAllSubmatch(raw, -1)
	require.NotEmpty(t, blocks, "the page has no yaml examples")

	var out []pageExample
	for _, block := range blocks {
		var doc config.Export
		dec := yaml.NewDecoder(bytes.NewReader(block[1]))
		dec.KnownFields(true)
		require.NoError(t, dec.Decode(&doc), "not a config export:\n%s", block[1])
		require.NotEmpty(t, doc.Objects, "an example document without objects:\n%s", block[1])

		m := config.NewManager(memory.New(), nil)
		require.NoError(t, m.Load(context.Background()))
		res, err := m.Apply(context.Background(), &doc, "docs", false)
		require.NoError(t, err, "kojo config apply would refuse:\n%s", block[1])
		require.Len(t, res, len(doc.Objects))

		for _, o := range doc.Objects {
			if o.Scope != store.ScopeOrg {
				_, err := skills.ParseRepoID(strings.TrimPrefix(o.Scope, "repo:"))
				require.True(t, strings.HasPrefix(o.Scope, "repo:") && err == nil, "scope %q is not org or repo:<forge/owner/name>", o.Scope)
			}
			content, err := json.Marshal(o.Content)
			require.NoError(t, err)
			v, err := config.DecodeObject(o.Object, content)
			require.NoError(t, err, "%s %s", o.Scope, o.Object)
			out = append(out, pageExample{scope: o.Scope, object: o.Object, value: v})
		}
	}
	return out
}

func TestObjectsPageHasAnExampleOfEveryObject(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range objectsPageExamples(t) {
		if strings.HasPrefix(e.object, config.ObjSkillPrefix) {
			seen[config.ObjSkillPrefix] = true
			continue
		}
		seen[e.object] = true
	}
	for _, object := range []string{
		config.ObjModels, config.ObjMergePolicy, config.ObjEgress, config.ObjActivation, config.ObjSkillsSource,
		config.ObjRepos, config.ObjRBAC, config.ObjSchedules, config.ObjMemory, config.ObjImprovement, config.ObjSkillPrefix,
		config.ObjLimits, config.ObjPlan, config.ObjReports, config.ObjAgents, config.ObjMCP, config.ObjKnowledge,
	} {
		assert.True(t, seen[object], "%s has no example on the page", object)
	}
}

// TestObjectsPageExamplesAgree checks what decoding alone does not: that the
// examples name things that exist, and do not contradict each other.
func TestObjectsPageExamplesAgree(t *testing.T) {
	list := objectsPageExamples(t)

	// What the examples refer to: the repositories of the repos example, the
	// built-in skills and the skills the page defines, the org's egress limits.
	var repos config.Repos
	var orgEgress *config.EgressLimits
	var rbac config.RBAC
	mcp := map[string]config.MCPSettings{} // by scope
	known := map[string]bool{}
	entries, err := builtin.FS.ReadDir(".")
	require.NoError(t, err)
	for _, e := range entries {
		known[e.Name()] = e.IsDir()
	}
	for _, e := range list {
		switch v := e.value.(type) {
		case config.Repos:
			require.Empty(t, repos.Repos, "more than one repos example")
			repos = v
		case config.EgressLimits:
			if e.scope == store.ScopeOrg {
				orgEgress = &v
			}
		case config.RBAC:
			rbac = v
		case config.MCPSettings:
			mcp[e.scope] = v
		case config.SkillFiles:
			known[strings.TrimPrefix(e.object, config.ObjSkillPrefix)] = true
		}
	}
	require.NotEmpty(t, repos.Repos)
	require.NotNil(t, orgEgress)
	skillExists := func(where, name string) {
		assert.True(t, known[name], "%s names the skill %q, which is neither built in nor defined on the page", where, name)
	}

	for _, e := range list {
		where := e.scope + " " + e.object
		if repo, ok := strings.CutPrefix(e.scope, "repo:"); ok {
			assert.True(t, repos.Repos[repo].Enabled, "%s: the repos example does not enable %s", where, repo)
		}
		switch v := e.value.(type) {
		case config.ModelSettings:
			for name, tier := range v.Tiers {
				for _, ref := range append([]config.ModelRef{{Provider: tier.Provider, Model: tier.Model}}, tier.Fallbacks...) {
					assert.True(t, ref.Provider != "mock" && slices.Contains(config.ModelProviders, ref.Provider),
						"%s: tier %s uses the provider %q", where, name, ref.Provider)
				}
			}
		case config.MergePolicy:
			if repo, ok := strings.CutPrefix(e.scope, "repo:"); ok && v.Mode == config.MergeAuto {
				assert.True(t, repos.Repos[repo].AllowAutoMerge, "%s: auto_merge needs allow_auto_merge in the repos example", where)
			}
		case config.Repos:
			for id, r := range v.Repos {
				for _, name := range r.Skills {
					skillExists(where+" "+id, name)
				}
				for event, list := range r.Auto {
					for _, name := range list {
						skillExists(where+" "+id+" "+event, name)
					}
				}
			}
		case config.Schedules:
			for _, sc := range v.Schedules {
				skillExists(where+" "+sc.Name, sc.Skill)
				for _, repo := range sc.Repos {
					assert.True(t, repos.Repos[repo].Enabled, "%s: schedule %s runs on %s, which the repos example does not enable", where, sc.Name, repo)
				}
			}
		case config.RBAC:
			for name, team := range v.Teams {
				for _, repo := range team.Repos {
					assert.True(t, repos.Repos[repo].Enabled, "%s: team %s owns %s, which the repos example does not enable", where, name, repo)
				}
			}
		case config.Limits:
			// The limits name teams the rbac example defines with
			// repositories, and repositories the repos example enables.
			for name := range v.Teams {
				assert.NotEmpty(t, rbac.Teams[name].Repos, "%s: team %s owns no repository in the rbac example", where, name)
			}
			for repo := range v.Repos {
				assert.True(t, repos.Repos[repo].Enabled, "%s: %s is not enabled in the repos example", where, repo)
			}
		case config.ImprovementSettings:
			for _, name := range v.Skills {
				skillExists(where, name)
			}
		case config.PlanSettings:
			for _, name := range v.Skills {
				skillExists(where, name)
			}
		case config.KnowledgeSettings:
			// The sources are servers of the MCP examples, as a session of
			// the scope sees them.
			servers := mcp[store.ScopeOrg]
			if e.scope != store.ScopeOrg {
				servers = config.MergeMCP(servers, mcp[e.scope])
			}
			assert.Empty(t, v.CheckSources(servers), where)
		case config.SkillFiles:
			// The files are a real skill, inside the egress limits the page
			// gives the org: resolution would not drop it.
			sk, err := skills.Parse(v.Files)
			require.NoError(t, err, where)
			assert.Equal(t, strings.TrimPrefix(e.object, config.ObjSkillPrefix), sk.Name, "%s: the object's name is the skill's name", where)
			assert.NoError(t, sk.CheckLimits(*orgEgress), where)
		}
	}
}

// The settings/knowledge examples hold only what their scope may hold, which
// the API checks and decoding alone does not: flags in the organization's
// object, git in a repository's.
func TestKnowledgeExamplesFitTheirScope(t *testing.T) {
	var org, repo []config.KnowledgeSettings
	for _, e := range objectsPageExamples(t) {
		k, ok := e.value.(config.KnowledgeSettings)
		if !ok {
			continue
		}
		assert.NoError(t, k.ValidateFor(e.scope), "%s %s", e.scope, e.object)
		if e.scope == store.ScopeOrg {
			org = append(org, k)
		} else {
			repo = append(repo, k)
		}
	}
	require.Len(t, org, 1, "one organization's example")
	require.Len(t, repo, 1, "one repository's example")
	assert.NotNil(t, org[0].Flags, "the organization's example shows flags")
	assert.NotEmpty(t, org[0].Curate.Sources, "and a source")
	assert.True(t, repo[0].GitPR(), "the repository's example shows git: pull_request")
}

var curlPut = regexp.MustCompile(`(?s)curl -X PUT "[^"]*[?&]object=([a-z_/-]+)".*?-d '(\{.*?\})'\n`)

// TestObjectsPageRequestBodies checks the objects the page writes with curl.
func TestObjectsPageRequestBodies(t *testing.T) {
	raw, err := os.ReadFile(objectsPage)
	require.NoError(t, err)
	calls := curlPut.FindAllSubmatch(raw, -1)
	require.NotEmpty(t, calls, "the page shows no PUT /api/v1/config/object")
	for _, c := range calls {
		var body struct {
			Content json.RawMessage `json:"content"`
			Message string          `json:"message"`
		}
		dec := json.NewDecoder(bytes.NewReader(c[2]))
		dec.DisallowUnknownFields()
		require.NoError(t, dec.Decode(&body), "%s", c[2])
		_, err := config.DecodeObject(string(c[1]), body.Content)
		assert.NoError(t, err, "%s", c[0])
	}
}
