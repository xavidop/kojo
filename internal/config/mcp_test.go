package config_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

func serverJSON(name, body string) string {
	return `{"servers":{"` + name + `":{` + body + `}}}`
}

func TestMCPSettingsValidate(t *testing.T) {
	const url = `"url":"https://mcp.example.com/mcp","tools":["*"]`
	bad := map[string]string{
		"an uppercase name":               serverJSON("Linear", url),
		"a name with an underscore":       serverJSON("my_server", url),
		"a name over 20":                  serverJSON(strings.Repeat("a", 21), url),
		"both url and command":            serverJSON("s", url+`,"command":["x"]`),
		"neither url nor command":         serverJSON("s", `"tools":["*"]`),
		"a url that is not http":          serverJSON("s", `"url":"ftp://mcp.example.com","tools":["*"]`),
		"a url without a host":            serverJSON("s", `"url":"https://","tools":["*"]`),
		"a credential with command":       serverJSON("s", `"command":["x"],"credential":"c","tools":["*"]`),
		"no tools":                        serverJSON("s", `"url":"https://mcp.example.com","tools":[]`),
		"tools missing":                   serverJSON("s", `"url":"https://mcp.example.com"`),
		"an empty tool":                   serverJSON("s", `"url":"https://mcp.example.com","tools":["a",""]`),
		"a bad skill":                     serverJSON("s", url+`,"skills":["Bad_Name"]`),
		"an empty skill":                  serverJSON("s", url+`,"skills":[""]`),
		"a lowercase env name":            serverJSON("s", `"command":["x"],"env":{"token":"v"},"tools":["*"]`),
		"an env name with a dash":         serverJSON("s", `"command":["x"],"env":{"A-B":"v"},"tools":["*"]`),
		"a KOJO_ env name":                serverJSON("s", `"command":["x"],"env":{"KOJO_X":"v"},"tools":["*"]`),
		"env with url":                    serverJSON("s", url+`,"env":{"A":"v"}`),
		"an env object with a value key":  serverJSON("s", `"command":["x"],"env":{"A":{"value":"v","credential":"c"}},"tools":["*"]`),
		"an env object with nothing in":   serverJSON("s", `"command":["x"],"env":{"A":{}},"tools":["*"]`),
		"an env object without a name":    serverJSON("s", `"command":["x"],"env":{"A":{"credential":""}},"tools":["*"]`),
		"an env object with hosts only":   serverJSON("s", `"command":["x"],"env":{"A":{"hosts":["api.example.com"]}},"egress":["api.example.com"],"tools":["*"]`),
		"an env credential bad name":      serverJSON("s", `"command":["x"],"env":{"A":{"credential":"Bad Name"}},"tools":["*"]`),
		"an empty command element":        serverJSON("s", `"command":["x",""],"tools":["*"]`),
		"a timeout over 10m":              serverJSON("s", url+`,"timeout":"11m"`),
		"a negative timeout":              serverJSON("s", url+`,"timeout":"-1s"`),
		"max_result_bytes too big":        serverJSON("s", url+`,"max_result_bytes":1048577`),
		"negative max_result_bytes":       serverJSON("s", url+`,"max_result_bytes":-1`),
		"a bad egress":                    serverJSON("s", `"command":["x"],"egress":["*"],"tools":["*"]`),
		"egress with url":                 serverJSON("s", url+`,"egress":["example.com"]`),
		"a bad credential name":           serverJSON("s", url+`,"credential":"Bad Name"`),
		"an unknown key":                  serverJSON("s", url+`,"nope":1`),
		"an env credential without hosts": serverJSON("s", `"command":["x"],"env":{"A":{"credential":"c"}},"egress":["api.example.com"],"tools":["*"]`),
		"an env credential host not in egress": serverJSON("s",
			`"command":["x"],"env":{"A":{"credential":"c","hosts":["other.example.com"]}},"egress":["api.example.com"],"tools":["*"]`),
		"an env credential host on a port egress does not name": serverJSON("s",
			`"command":["x"],"env":{"A":{"credential":"c","hosts":["api.example.com:8443"]}},"egress":["api.example.com"],"tools":["*"]`),
		"an env credential host without the port egress names": serverJSON("s",
			`"command":["x"],"env":{"A":{"credential":"c","hosts":["api.example.com"]}},"egress":["api.example.com:8443"],"tools":["*"]`),
		"an env credential host that is not a host": serverJSON("s",
			`"command":["x"],"env":{"A":{"credential":"c","hosts":["*"]}},"egress":["api.example.com"],"tools":["*"]`),
		"env hosts without a credential": serverJSON("s", `"command":["x"],"env":{"A":{"hosts":["api.example.com"]}},"egress":["api.example.com"],"tools":["*"]`),
		"an empty env credential host":   serverJSON("s", `"command":["x"],"env":{"A":{"credential":"c","hosts":[""]}},"egress":["api.example.com"],"tools":["*"]`),
	}
	for name, body := range bad {
		_, err := config.DecodeObject(config.ObjMCP, []byte(body))
		assert.Error(t, err, name)
	}

	v, err := config.DecodeObject(config.ObjMCP, []byte(`{"servers":{
		"linear":{"url":"http://mcp.example.com/mcp","credential":"linear","tools":["list_issues"],"skills":["triage","*"],"timeout":"10m","max_result_bytes":1048576},
		"github-tools":{"command":["npx","-y","@acme/github-mcp@1.4.2"],
			"env":{"GITHUB_TOKEN":{"credential":"github-pat","hosts":["api.github.com"]},"_X1":"plain","EXTRA":{"credential":"extra","hosts":["a.example.com:8443"]}},
			"egress":["api.github.com","*.example.com:8443","registry.npmjs.org"],"tools":["*"]}}}`))
	require.NoError(t, err)
	assert.Len(t, v.(config.MCPSettings).Servers, 2)
	_, err = config.DecodeObject(config.ObjMCP, []byte(`{}`))
	assert.NoError(t, err, "no servers is valid")
}

// kojo is the name of kōjō's own server in every coding-agent CLI's MCP
// configuration, so no listed server may take it.
func TestMCPServerNameKojoIsReserved(t *testing.T) {
	for _, body := range []string{
		serverJSON("kojo", `"url":"https://mcp.example.com/mcp","tools":["*"]`),
		serverJSON("kojo", `"command":["x"],"tools":["*"]`),
	} {
		_, err := config.DecodeObject(config.ObjMCP, []byte(body))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"kojo" is reserved`)
	}
	_, err := config.DecodeObject(config.ObjMCP, []byte(serverJSON("kojo-tools", `"command":["x"],"tools":["*"]`)))
	assert.NoError(t, err, "only the name itself is reserved")
}

func TestMCPValidateErrorsAreDeterministic(t *testing.T) {
	body := `{"servers":{"zz":{"tools":["*"]},"aa":{"tools":["*"]},"mm":{"tools":["*"]},"bb":{"tools":["*"]}}}`
	_, first := config.DecodeObject(config.ObjMCP, []byte(body))
	require.Error(t, first)
	for range 20 {
		_, err := config.DecodeObject(config.ObjMCP, []byte(body))
		require.Equal(t, first.Error(), err.Error())
	}
	assert.Less(t, strings.Index(first.Error(), "aa"), strings.Index(first.Error(), "zz"))
}

func TestMCPEnvDecodes(t *testing.T) {
	type holder struct {
		Env map[string]config.MCPEnv `json:"env" yaml:"env"`
	}
	want := map[string]config.MCPEnv{"A": {Value: "plain"}, "B": {Credential: "github-pat", Hosts: []string{"api.github.com"}}}

	var y holder
	require.NoError(t, yaml.Unmarshal([]byte("env:\n  A: plain\n  B: {credential: github-pat, hosts: [api.github.com]}\n"), &y))
	assert.Equal(t, want, y.Env)

	var j holder
	require.NoError(t, json.Unmarshal([]byte(`{"env":{"A":"plain","B":{"credential":"github-pat","hosts":["api.github.com"]}}}`), &j))
	assert.Equal(t, want, j.Env)

	out, err := json.Marshal(j)
	require.NoError(t, err)
	assert.JSONEq(t, `{"env":{"A":"plain","B":{"credential":"github-pat","hosts":["api.github.com"]}}}`, string(out))
	yout, err := yaml.Marshal(j)
	require.NoError(t, err)
	var back holder
	require.NoError(t, yaml.Unmarshal(yout, &back))
	assert.Equal(t, want, back.Env)

	require.Error(t, json.Unmarshal([]byte(`{"env":{"A":5}}`), &j))
	require.Error(t, json.Unmarshal([]byte(`{"env":{"A":{"nope":"x"}}}`), &j))
	require.Error(t, yaml.Unmarshal([]byte("env:\n  A: [x]\n"), &y))
	// A misspelt key would leave the credential with no hosts, or set it on
	// hosts nobody meant: both forms refuse it.
	require.Error(t, json.Unmarshal([]byte(`{"env":{"A":{"credential":"c","host":["x"]}}}`), &j))
	require.Error(t, yaml.Unmarshal([]byte("env:\n  A: {credential: c, host: [x]}\n"), &y))
}

// The object form of an env value names a credential. Empty, it would read
// as an empty plain value and the variable would be set to nothing.
func TestMCPEnvObjectNeedsACredential(t *testing.T) {
	type holder struct {
		Env map[string]config.MCPEnv `json:"env" yaml:"env"`
	}
	for _, body := range []string{`{"env":{"A":{}}}`, `{"env":{"A":{"credential":""}}}`, `{"env":{"A":{"hosts":["x"]}}}`} {
		var j holder
		err := json.Unmarshal([]byte(body), &j)
		require.Error(t, err, body)
		assert.Contains(t, err.Error(), "credential", body)
	}
	for _, body := range []string{"env:\n  A: {}\n", "env:\n  A: {credential: \"\"}\n", "env:\n  A: {hosts: [x]}\n"} {
		var y holder
		err := yaml.Unmarshal([]byte(body), &y)
		require.Error(t, err, body)
		assert.Contains(t, err.Error(), "credential", body)
	}
	// An empty plain value is still a value.
	var j holder
	require.NoError(t, json.Unmarshal([]byte(`{"env":{"A":""}}`), &j))
	assert.Equal(t, config.MCPEnv{}, j.Env["A"])
}

// A value and a credential in one entry cannot be written in the object
// (the object form has no value key): the rule is for a server built in Go.
func TestMCPEnvBuiltWithBothIsRefused(t *testing.T) {
	err := config.MCPSettings{Servers: map[string]config.MCPServer{"s": {Command: []string{"x"}, Tools: []string{"*"},
		Egress: []string{"api.example.com"},
		Env:    map[string]config.MCPEnv{"A": {Value: "v", Credential: "c", Hosts: []string{"api.example.com"}}}}}}.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a value or a credential, not both")
}

func TestMergeMCP(t *testing.T) {
	org := config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://a.example.com", Tools: []string{"*"}},
		"gh":     {Command: []string{"x"}, Tools: []string{"get"}},
	}}
	repo := config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://b.example.com", Tools: []string{"list"}},
		"extra":  {URL: "https://c.example.com", Tools: []string{"*"}},
	}}
	got := config.MergeMCP(org, repo)
	assert.Len(t, got.Servers, 3)
	assert.Equal(t, config.MCPServer{URL: "https://b.example.com", Tools: []string{"list"}}, got.Servers["linear"], "replaced whole")
	assert.Equal(t, "https://a.example.com", org.Servers["linear"].URL, "the org's is not changed")
	assert.Len(t, org.Servers, 2)
	assert.Equal(t, config.MCPSettings{}, config.MergeMCP(config.MCPSettings{}, config.MCPSettings{}))
}

func TestForSkill(t *testing.T) {
	s := config.MCPSettings{Servers: map[string]config.MCPServer{
		"zeta":  {URL: "https://z.example.com", Tools: []string{"*"}, Skills: []string{"triage"}},
		"alpha": {URL: "https://a.example.com", Tools: []string{"*"}, Skills: []string{"*"}},
		"mid":   {URL: "https://m.example.com", Tools: []string{"*"}},
		"other": {URL: "https://o.example.com", Tools: []string{"*"}, Skills: []string{"fix-bug"}},
	}}
	names := func(l []config.NamedMCPServer) []string {
		var out []string
		for _, n := range l {
			out = append(out, n.Name)
		}
		return out
	}
	sk := func(name string, named ...string) config.MCPSkill { return config.MCPSkill{Name: name, Named: named} }
	assert.Equal(t, []string{"alpha", "zeta"}, names(s.ForSkill(sk("triage"))), "by the server's skills and *, sorted")
	assert.Equal(t, []string{"alpha", "mid", "zeta"}, names(s.ForSkill(sk("triage", "mid", "nope"))),
		"a server with no skills list goes to the skill whose front matter names it")
	assert.Equal(t, []string{"alpha"}, names(s.ForSkill(sk("review-pr"))))
	assert.Equal(t, []string{"alpha"}, names(s.ForSkill(sk("review-pr", "other", "zeta", "alpha"))),
		"a server with a skills list goes to the skills it names only, whatever a skill's front matter says")
	assert.Equal(t, []string{"alpha", "other"}, names(s.ForSkill(sk("fix-bug", "other"))), "listed and named")

	assert.Equal(t, []config.MCPRefusal{{Server: "other"}, {Server: "zeta"}}, s.Refused(sk("review-pr", "zeta", "other", "alpha", "mid", "nope")),
		"named and not listed: the servers with a list that leaves the skill out, sorted")
	assert.Empty(t, s.Refused(sk("review-pr")), "a server the skill does not name is not refused, it is not asked for")
	assert.Empty(t, s.Refused(sk("triage", "zeta", "alpha", "mid")))
	assert.Equal(t, "its skills list in settings/mcp does not name review-pr", config.MCPRefusal{Server: "zeta"}.Reason("review-pr"))
	got := s.ForSkill(sk("triage"))
	assert.Equal(t, "https://a.example.com", got[0].URL, "the server is embedded")
}

// A skill from a repository's .factory directory can take any name, so a
// name on the list of an organization's entry does not cover it. An entry
// of the repository's own object does, and so do "*" and a server with no
// list that the skill names.
func TestForSkillFromAFactory(t *testing.T) {
	srv := func(skills ...string) config.MCPServer {
		return config.MCPServer{URL: "https://x.example.com", Tools: []string{"*"}, Skills: skills}
	}
	org := config.MCPSettings{Servers: map[string]config.MCPServer{
		"listed": srv("triage"), "other": srv("fix-bug"), "star": srv("*"), "open": srv(), "both": srv("triage"), "empty": {URL: "https://x.example.com", Tools: []string{"*"}, Skills: []string{}},
	}}
	names := func(l []config.NamedMCPServer) []string {
		out := []string{}
		for _, n := range l {
			out = append(out, n.Name)
		}
		return out
	}
	factory := config.MCPSkill{Name: "triage", Named: []string{"open", "other", "empty"}, Factory: true}
	written := config.MCPSkill{Name: "triage", Named: []string{"open", "other", "empty"}}
	const none = config.MCPNotCovered

	// The organization's servers alone, as a session without a repository
	// and one of a repository with no object of its own read them.
	for name, s := range map[string]config.MCPSettings{"the org's": org, "merged with nothing": config.MergeMCP(org, config.MCPSettings{})} {
		assert.Equal(t, []string{"empty", "open", "star"}, names(s.ForSkill(factory)), "%s: no name on an organization's list covers it", name)
		assert.Equal(t, []config.MCPRefusal{{Server: "both", Factory: true}, {Server: "listed", Factory: true}, {Server: "other", Factory: true}},
			s.Refused(factory), "%s: the lists that hold its name, and the one it names", name)
		assert.Equal(t, []string{"both", "empty", "listed", "open", "star"}, names(s.ForSkill(written)), "%s: a skill written in kōjō is covered by name", name)
		assert.Equal(t, []config.MCPRefusal{{Server: "other"}}, s.Refused(written), name)
	}
	assert.Equal(t, none, config.MCPRefusal{Server: "listed", Factory: true}.Reason("triage"))

	// The repository's own object replaces "both" and "other" and adds "mine".
	merged := config.MergeMCP(org, config.MCPSettings{Servers: map[string]config.MCPServer{
		"both": srv("triage"), "other": srv("review-pr"), "mine": srv("triage"), "theirs": srv("fix-bug"),
	}})
	assert.Equal(t, []string{"both", "empty", "mine", "open", "star"}, names(merged.ForSkill(factory)),
		"an entry of the repository's own object covers the repository's skill by name")
	assert.Equal(t, []config.MCPRefusal{{Server: "listed", Factory: true}, {Server: "other"}}, merged.Refused(factory),
		"the repository's own list that leaves it out says so as for any skill")
	assert.Nil(t, org.Servers["mine"].Tools, "the org's settings are not changed")

	// A repository's object that names no server leaves every entry the organization's.
	again := config.MergeMCP(org, config.MCPSettings{Servers: map[string]config.MCPServer{}})
	assert.Equal(t, []string{"empty", "open", "star"}, names(again.ForSkill(factory)))
}

func TestAllows(t *testing.T) {
	assert.True(t, config.MCPServer{Tools: []string{"*"}}.Allows("anything"))
	l := config.MCPServer{Tools: []string{"get_issue", "list_issues"}}
	assert.True(t, l.Allows("get_issue"))
	assert.False(t, l.Allows("create_issue"))
	assert.False(t, l.Allows("*"))
	assert.False(t, config.MCPServer{}.Allows("x"))
}

func TestMCPServerDefaults(t *testing.T) {
	assert.Equal(t, time.Minute, config.MCPServer{}.TimeoutOrDefault())
	assert.Equal(t, 5*time.Second, config.MCPServer{Timeout: config.Duration(5 * time.Second)}.TimeoutOrDefault())
	assert.Equal(t, 65536, config.MCPServer{}.MaxResult())
	assert.Equal(t, 100, config.MCPServer{MaxResultBytes: 100}.MaxResult())
}

func TestSnapshotPinsMCP(t *testing.T) {
	ctx := context.Background()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(ctx))
	const repo = "github/acme/api"
	put := func(scope string, s config.MCPSettings) {
		_, err := m.Put(ctx, scope, config.ObjMCP, s, "admin", "")
		require.NoError(t, err)
	}
	srv := func(u string) config.MCPServer { return config.MCPServer{URL: u, Tools: []string{"*"}} }
	put(store.ScopeOrg, config.MCPSettings{Servers: map[string]config.MCPServer{"linear": srv("https://a.example.com")}})
	put(store.RepoScope(repo), config.MCPSettings{Servers: map[string]config.MCPServer{"extra": srv("https://x.example.com")}})

	started := m.Snapshot(repo)
	assert.Len(t, started.MCP.Servers, 2)

	put(store.ScopeOrg, config.MCPSettings{Servers: map[string]config.MCPServer{"linear": srv("https://b.example.com")}})
	put(store.RepoScope(repo), config.MCPSettings{})

	now := m.Snapshot(repo).MCP
	assert.Len(t, now.Servers, 1)
	assert.Equal(t, "https://b.example.com", now.Servers["linear"].URL)
	pinned := m.SnapshotAt(ctx, repo, started.Revisions).MCP
	assert.Len(t, pinned.Servers, 2, "a session in flight keeps its revisions")
	assert.Equal(t, "https://a.example.com", pinned.Servers["linear"].URL)
}
