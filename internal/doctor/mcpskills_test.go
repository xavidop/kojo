package doctor_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// scopedResolver gives each scope ("" is the org) its skills; a scope it
// does not hold fails to resolve.
type scopedResolver map[string][]*skills.Skill

func (f scopedResolver) Resolve(_ context.Context, repo string, _ *config.Snapshot) (*skills.Set, error) {
	list, ok := f[repo]
	if !ok {
		return nil, errors.New("the skills repository does not answer")
	}
	set := &skills.Set{Skills: map[string]*skills.Skill{}}
	for _, sk := range list {
		set.Skills[sk.Name] = sk
	}
	return set, nil
}

func skillNaming(name, layer string, servers ...string) *skills.Skill {
	return &skills.Skill{Meta: skills.Meta{Name: name, MCP: servers}, Layer: layer}
}

// dashboardSkill is the skill as a revision written in kōjō.
func dashboardSkill(sk *skills.Skill) *skills.Skill {
	sk.Revision = "rev_1"
	return sk
}

// A server's skills list is a limit, so a skill whose front matter names a
// server whose list leaves it out runs without that server's tools. Doctor
// warns about each such skill and server, for the org's skills and for each
// enabled repository's where they differ, and never fails for it. A skill
// from a repository's .factory (the repository's layer, no revision) is
// covered by no name on the org's list, its own name included: doctor
// warns about that too, and says what does give it the server.
func TestDoctorWarnsForASkillAServersListLeavesOut(t *testing.T) {
	const api, web, broken = "forgejo/acme/api", "forgejo/acme/web", "forgejo/acme/broken"
	local := func(skills ...string) config.MCPServer {
		return config.MCPServer{Command: []string{"mcp-server"}, Tools: []string{"*"}, Skills: skills}
	}
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		put := func(scope, obj string, v any) {
			_, err := cfg.Put(ctx, scope, obj, v, "test", "")
			require.NoError(t, err)
		}
		put(store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
			api: {Enabled: true}, web: {Enabled: true}, broken: {Enabled: true}, "forgejo/acme/off": {Enabled: false}}})
		put(store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
			"linear": local("triage"), // a limit
			"open":   local(),         // no list: whoever names it
			"all":    local("*"),      // every skill
		}})
		// web's own linear names another skill.
		put(store.RepoScope(web), config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"linear": local("fix-bug")}})
	})
	org := []*skills.Skill{
		skillNaming("triage", skills.LayerBuiltin, "linear", "open", "all"),
		skillNaming("fix-bug", skills.LayerOrg, "linear", "open", "all"),
		skillNaming("review-pr", skills.LayerBuiltin),
	}
	resolver := scopedResolver{
		"": org,
		// api's .factory has a triage of its own, which takes the name the
		// org's list holds without naming the server, and a fix-bug that
		// names it. Its ship was written in the dashboard.
		api: {skillNaming("triage", skills.LayerRepo), skillNaming("fix-bug", skills.LayerRepo, "linear"), org[2],
			dashboardSkill(skillNaming("ship", skills.LayerRepo, "linear", "nowhere"))},
		web:                org,
		"forgejo/acme/off": {skillNaming("ghost", skills.LayerRepo, "linear")},
	}
	r := doctor.Run(context.Background(), doctor.Deps{Boot: &config.Boot{}, Config: cfg, Skills: resolver})

	var got []string
	for _, c := range r.Checks {
		if strings.HasPrefix(c.Name, "mcp ") && strings.Contains(c.Name, " skill ") {
			got = append(got, c.Name)
			assert.Equal(t, doctor.Warn, c.Status, "%s is a warning, never a failure", c.Name)
		}
	}
	assert.Equal(t, []string{
		"mcp linear skill fix-bug",        // the org's fix-bug
		"mcp linear skill fix-bug " + api, // api's own copy of it
		"mcp linear skill ship " + api,    // api's own skill
		"mcp linear skill triage " + api,  // api's .factory skill of the listed name
		"mcp linear skill triage " + web,  // web's linear lists fix-bug only
	}, got, "one warning per skill and server, a repository's only where it differs from the org's")

	d := detail(r, "mcp linear skill fix-bug")
	assert.Contains(t, d, "fix-bug")
	assert.Contains(t, d, "linear")
	assert.Contains(t, d, "adds fix-bug to the server's skills")
	assert.Contains(t, d, "takes linear out of its mcp list")
	assert.Contains(t, detail(r, "mcp linear skill ship "+api), "adds ship to the server's skills", "a skill written in kōjō is covered by name")

	// A .factory skill: adding its name to the org's list would change
	// nothing, so the advice is the repository's own entry.
	for _, name := range []string{"mcp linear skill triage " + api, "mcp linear skill fix-bug " + api} {
		d := detail(r, name)
		assert.Contains(t, d, "comes from the repository's .factory", name)
		assert.Contains(t, d, "the organization's settings/mcp", name)
		assert.Contains(t, d, "an entry for linear in the repository's own settings/mcp", name)
		assert.NotContains(t, d, "to the server's skills", name)
	}
	assert.NotContains(t, detail(r, "mcp linear skill triage "+api), "mcp list", "the skill's front matter does not name the server")
	assert.Contains(t, detail(r, "mcp linear skill fix-bug "+api), "takes linear out of its mcp list")

	// Without a resolver nothing is said, and nothing fails.
	r = doctor.Run(context.Background(), doctor.Deps{Boot: &config.Boot{}, Config: cfg})
	for _, c := range r.Checks {
		assert.NotContains(t, c.Name, " skill ")
	}
}

// barrier makes handlers wait until n requests are in flight at once, or
// give up after a while; together says whether they ever were.
type barrier struct {
	n        int32
	inFlight atomic.Int32
	together atomic.Bool
	all      chan struct{}
	once     sync.Once
}

func newBarrier(n int32) *barrier { return &barrier{n: n, all: make(chan struct{})} }

func (b *barrier) wait() {
	if b.inFlight.Add(1) >= b.n {
		b.together.Store(true)
		b.once.Do(func() { close(b.all) })
	}
	defer b.inFlight.Add(-1)
	select {
	case <-b.all:
	case <-time.After(3 * time.Second):
	}
}

// Doctor asks the providers and the MCP servers at the same time, not one
// after another: an install with several engines, servers and repositories
// would otherwise wait for the sum of their answers. The report keeps its
// order.
func TestDoctorProbesAtTheSameTime(t *testing.T) {
	engines := newBarrier(3)
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engines.wait()
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer prov.Close()
	servers := newBarrier(2)
	var auth atomic.Value
	inner := mcpServer(t, &auth, "search")
	gate := func() *httptest.Server {
		var first sync.Once
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			first.Do(servers.wait)
			r2 := r.Clone(r.Context())
			u, _ := url.Parse(inner.URL)
			r2.URL.Scheme, r2.URL.Host, r2.RequestURI = u.Scheme, u.Host, ""
			resp, err := http.DefaultTransport.RoundTrip(r2)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			for k, v := range resp.Header {
				w.Header()[k] = v
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}))
		t.Cleanup(s.Close)
		return s
	}
	one, two := gate(), gate()
	boot := devBoot(map[string]config.NamedCredential{"k": {Value: testKey}})
	engine := func(model string) config.EngineConfig {
		return config.EngineConfig{Credential: "k", Model: model, BaseURL: prov.URL, Price: price,
			Version: "1.0.0", Timeout: config.Duration(10 * time.Minute)}
	}
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		put := func(scope, obj string, v any) {
			_, err := cfg.Put(ctx, scope, obj, v, "test", "")
			require.NoError(t, err)
		}
		put(store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{"forgejo/acme/api": {Enabled: true}}})
		put(store.ScopeOrg, config.ObjAgents, config.AgentSettings{Engines: map[string]config.EngineConfig{
			"codex": engine("gpt-6.2-sol"), "grok": engine("grok-4.6")}})
		put(store.RepoScope("forgejo/acme/api"), config.ObjAgents, config.AgentSettings{Engines: map[string]config.EngineConfig{
			"codex": engine("gpt-6.2-astra")}})
		put(store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
			"one": {URL: one.URL, Tools: []string{"search"}}, "two": {URL: two.URL, Tools: []string{"search"}}}})
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: boot, Config: cfg})

	var names []string
	for _, c := range r.Checks {
		if strings.HasPrefix(c.Name, "agents ") || strings.HasPrefix(c.Name, "mcp ") {
			names = append(names, c.Name)
			assert.Equal(t, doctor.OK, c.Status, "%s: %s", c.Name, c.Detail)
		}
	}
	assert.Equal(t, []string{"agents codex", "agents grok", "agents codex forgejo/acme/api", "mcp one", "mcp two"}, names, "in the order of the report")
	assert.True(t, engines.together.Load(), "the three engines were asked at the same time")
	assert.True(t, servers.together.Load(), "the two servers were dialled at the same time")
}

// Without a configuration to read, the checks of its engines and servers
// say that they did not run.
func TestDoctorSaysWhenEnginesAndServersWereNotChecked(t *testing.T) {
	r := doctor.Run(context.Background(), doctor.Deps{Boot: &config.Boot{}})
	assert.Equal(t, doctor.Skip, status(r, "agents"))
	assert.Equal(t, doctor.Skip, status(r, "mcp"))
	assert.Contains(t, detail(r, "agents"), "no configuration")
}

// A server that got the credential chooses the host it redirects to, and
// can write the credential into it: whole, in another case, or a key the
// address itself holds. No scrub finds every form, so the detail says in
// fixed words that the server redirected to another host and does not name
// it. The host is in doctor's log, with the values it knows taken out.
func TestDoctorMCPRedirectHostIsNotShown(t *testing.T) {
	const fixed = "cannot connect: redirected to another host: configure the server at its final address"
	const mixed, inQuery = "Sk-Test-SECRET-0123456789", "query-secret-0123456789"
	for _, tc := range []struct {
		name, credential, query, target string
		logged                          string
	}{
		{name: "the credential as it is", credential: testKey, target: testKey + ".example.test", logged: "[redacted].example.test"},
		{name: "the credential in another case", credential: mixed, target: strings.ToLower(mixed) + ".example.test"},
		{name: "a key of the address", query: "?api_key=" + inQuery, target: inQuery + ".example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://"+tc.target+"/x", http.StatusFound)
			}))
			defer srv.Close()
			var log bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(old)

			boot := &config.Boot{Dev: true}
			server := config.MCPServer{URL: srv.URL + "/mcp" + tc.query, Tools: []string{"*"}}
			if tc.credential != "" {
				boot.Credentials = map[string]config.NamedCredential{"docs": {Value: tc.credential}}
				server.Credential = "docs"
			}
			s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot}, "x", server)
			assert.Equal(t, doctor.Fail, s)
			assert.Equal(t, fixed, d, "the host is not named")
			_, failed := doctor.ListMCPTools(context.Background(), doctor.MCPProbe{Boot: boot}, "x", server)
			assert.Equal(t, fixed, failed, "nor in what GET /api/v1/mcp/servers answers")
			require.Contains(t, log.String(), "mcp server check failed", "the failure is logged")
			if tc.logged != "" {
				assert.Contains(t, log.String(), tc.logged, "the log has the host, without the credential")
				assert.NotContains(t, log.String(), tc.credential)
			}
		})
	}
}

// The detail of a failed check is fixed words, so nothing is taken out of
// it: a short part of the address (a one-letter user, a query of one
// letter) used to blank that letter wherever the words had it.
func TestDoctorMCPDetailIsNotScrubbed(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(gone.URL, "http://")
	gone.Close()
	s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: &config.Boot{Dev: true}}, "x",
		config.MCPServer{URL: "http://e@" + addr + "/mcp?o", Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "cannot connect: the connection was refused or could not be made", d)
}

// What an admin wrote into a server's address itself (a key in its query,
// a password before its host) is kept out of doctor's log as the
// credential is: the transport's error quotes the whole address.
func TestDoctorMCPLogLeavesOutWhatTheAddressHolds(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(gone.URL, "http://")
	gone.Close()
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	const inQuery, password = "query-secret-0123456789", "pass-secret-0123456789"
	boot := &config.Boot{Dev: true}
	s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot}, "x",
		config.MCPServer{URL: "http://bot:" + password + "@" + addr + "/mcp?api_key=" + inQuery, Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
	assert.NotContains(t, d, inQuery)
	assert.NotContains(t, d, password)
	require.Contains(t, log.String(), "mcp server check failed", "the failure is logged")
	assert.NotContains(t, log.String(), inQuery)
	assert.NotContains(t, log.String(), password)
}

// The log line of a failed probe takes out the address's own secrets and
// the credential's whole, longest first: a credential's value inside the
// address's query used to be taken out first, which left the rest of the
// query to the log.
func TestDoctorMCPLogTakesTheAddressQueryOutWhole(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close() // refused: the error quotes the address
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	boot := &config.Boot{Dev: true, Credentials: map[string]config.NamedCredential{"docs": {Value: testKey}}}
	server := config.MCPServer{URL: addr + "/mcp?q=" + testKey + "-rest-of-the-query", Credential: "docs", Tools: []string{"*"}}
	s, _ := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot}, "x", server)
	assert.Equal(t, doctor.Fail, s)
	require.Contains(t, log.String(), "mcp server check failed")
	assert.Contains(t, log.String(), "[redacted]", "the address is quoted, scrubbed")
	assert.NotContains(t, log.String(), testKey)
	assert.NotContains(t, log.String(), "rest-of-the-query", "the query goes whole")
}
