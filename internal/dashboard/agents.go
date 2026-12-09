package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/store"
)

const (
	// verdictTTL is how long a doctor verdict of an engine is kept, so a page
	// load does not send every engine's key to its provider each time.
	verdictTTL = 60 * time.Second
	// probeWidth is how many engines or servers are checked at once.
	probeWidth = 8
	// maxLiveTools bounds the tools listed for one server.
	maxLiveTools = 500
	// maxLiveDescription bounds, in bytes, what is returned of one tool's
	// description: the server's own text, shown as a hint in a form.
	maxLiveDescription = 1024
)

// The checks behind the two routes, as variables so that a test can put a
// check that panics in their place. Both resolve credentials and logins
// with Deps.Logins, the server's one resolver.
var (
	checkEngine  = doctor.CheckEngineWith
	listMCPTools = doctor.ListMCPTools
)

// probeTimeout bounds the check of one engine or one MCP server. A
// variable so a test can shorten it.
var probeTimeout = 10 * time.Second

// verdict is doctor's answer for one engine entry.
type verdict struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// verdictCache keeps verdicts per engine name and configuration, per
// process, and runs one probe per entry at a time: requests that arrive
// while an entry is being probed wait for that probe's verdict. The zero
// value is ready to use.
type verdictCache struct {
	mu     sync.Mutex
	m      map[string]cachedVerdict
	flight map[string]chan struct{}
}

type cachedVerdict struct {
	v       verdict
	expires time.Time
}

// do returns the verdict kept for key, or runs probe for it. Of the
// callers that find none kept, one probes and the others wait for it; a
// probe that panicked keeps nothing, and the next caller probes again.
func (c *verdictCache) do(key string, probe func() verdict) verdict {
	for {
		c.mu.Lock()
		if e, ok := c.m[key]; ok && !time.Now().After(e.expires) {
			c.mu.Unlock()
			return e.v
		}
		done, busy := c.flight[key]
		if !busy {
			if c.flight == nil {
				c.flight = map[string]chan struct{}{}
			}
			done = make(chan struct{})
			c.flight[key] = done
			c.mu.Unlock()
			return c.lead(key, done, probe)
		}
		c.mu.Unlock()
		<-done
	}
}

// lead runs the probe for key and keeps its verdict.
func (c *verdictCache) lead(key string, done chan struct{}, probe func() verdict) verdict {
	kept := false
	var v verdict
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.flight, key)
		close(done)
		if !kept {
			return
		}
		if c.m == nil {
			c.m = map[string]cachedVerdict{}
		}
		now := time.Now()
		for k, e := range c.m {
			if now.After(e.expires) {
				delete(c.m, k)
			}
		}
		c.m[key] = cachedVerdict{v, now.Add(verdictTTL)}
	}()
	v = probe()
	kept = true
	return v
}

// engineRow is one engine of GET /agents.
type engineRow struct {
	Engine  string   `json:"engine"`
	Model   string   `json:"model"`
	Version string   `json:"version"`
	Skills  []string `json:"skills"`
	Default bool     `json:"default"`
	Doctor  verdict  `json:"doctor"`
}

// agents is GET /api/v1/agents[?repo=<id>]: the engines that apply (the
// org's, merged with the repository's when repo is set) and kōjō's own
// agent, each with the skills that run on it and doctor's verdict. A
// verdict is kept 60 seconds per engine entry, and kojo is never probed.
func (s *Server) agents(w http.ResponseWriter, r *http.Request) {
	if s.d.Config == nil {
		writeError(w, http.StatusServiceUnavailable, "no config: engines are not available")
		return
	}
	repo := r.URL.Query().Get("repo")
	if repo != "" && !validScope(store.RepoScope(repo)) {
		s.fail(w, r, bad("repo must be <forge>/<owner>/<name>"))
		return
	}
	set := s.d.Config.Snapshot(repo).Agents
	def := set.EngineFor("")

	rows := []engineRow{{
		Engine:  config.EngineKojo,
		Skills:  skillsOn(set, config.EngineKojo),
		Default: def == config.EngineKojo,
		Doctor:  verdict{Status: doctor.OK, Detail: "kōjō's own agent: no coding-agent CLI"},
	}}
	names := make([]string, 0, len(set.Engines))
	for n := range set.Engines {
		names = append(names, n)
	}
	slices.Sort(names)
	cli := make([]engineRow, len(names))
	row := func(i int, v verdict) {
		n := names[i]
		cfg := set.Engines[n]
		cli[i] = engineRow{
			Engine: n, Model: cfg.Model, Version: cfg.Version,
			Skills: skillsOn(set, n), Default: def == n,
			Doctor: v,
		}
	}
	s.forEach(len(names), func(i int) { row(i, s.engineVerdict(r.Context(), names[i], set.Engines[names[i]])) },
		func(i int) { row(i, verdict{Status: doctor.Fail, Detail: doctor.Unexpected}) })
	writeJSON(w, http.StatusOK, append(rows, cli...))
}

// skillsOn lists the skills the settings name for an engine.
func skillsOn(set config.AgentSettings, engine string) []string {
	out := []string{}
	for sk, e := range set.Skills {
		if e == engine {
			out = append(out, sk)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Server) engineVerdict(ctx context.Context, name string, cfg config.EngineConfig) verdict {
	b, _ := json.Marshal(cfg)
	key := name + "\x00" + string(b)
	return s.verdicts.do(key, func() verdict {
		// The verdict is kept for every reader, and requests that arrive
		// meanwhile wait for it, so the probe does not end with the
		// request that started it: a tab closed while the page loaded
		// would leave a failure that says nothing about the engine. It
		// has its own time limit.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
		defer cancel()
		st, det := checkEngine(ctx, s.d.Boot, s.d.Logins, name, cfg)
		return verdict{Status: st, Detail: det}
	})
}

// clipText cuts s to at most max bytes, at a character boundary, and marks
// the cut.
func clipText(s string, max int) string {
	const mark = "…"
	if len(s) <= max {
		return s
	}
	cut := max - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

// forEach runs f for 0..n-1, probeWidth at a time, and waits. Each f runs
// in a goroutine of its own, where net/http does not catch a panic and one
// would end the process: it is logged with its stack, and panicked(i)
// writes the row instead, in fixed words (doctor.Unexpected).
func (s *Server) forEach(n int, f, panicked func(i int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, probeWidth)
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if p := recover(); p != nil {
					s.d.Log.Error("a check panicked", "panic", p, "stack", string(debug.Stack()))
					panicked(i)
				}
			}()
			f(i)
		}()
	}
	wg.Wait()
}

// liveTool is a tool a server offers now. Its name and description come
// from the server: data, not instructions.
type liveTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	ReadOnly    bool   `json:"read_only"`
	Destructive bool   `json:"destructive"`
}

// serverRow is one server of GET /mcp/servers. Live is null for a command
// server (it runs in a session's sandbox and is not dialled) and for a url
// server that could not be listed, with Error saying why in fixed words.
type serverRow struct {
	Name         string     `json:"name"`
	URL          string     `json:"url,omitempty"`
	Command      []string   `json:"command,omitempty"`
	ToolsAllowed []string   `json:"tools_allowed"`
	Skills       []string   `json:"skills"`
	Live         []liveTool `json:"live"`
	Error        string     `json:"error,omitempty"`
	// Login says how kōjō signs in to the server.
	Login serverLogin `json:"login"`
}

// serverLogin is how kōjō signs in to an MCP server: Kind is none,
// credential, oauth or client_credentials (config.MCPServer.LoginKind),
// and Status, for a login kōjō keeps (oauth and client_credentials),
// mcplogin.State's: connected, not_connected, needs_login or no_key.
// Status is empty for the other kinds, and when the login could not be
// read (logged).
type serverLogin struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
}

// mcpServers is GET /api/v1/mcp/servers[?scope=org|repo:<id>]: the servers
// that apply in the scope (a repository's merged over the org's), with the
// tools each url server offers now and how each signs in (serverLogin).
// Credentials are not shown.
func (s *Server) mcpServers(w http.ResponseWriter, r *http.Request) {
	if s.d.Config == nil {
		writeError(w, http.StatusServiceUnavailable, "no config: servers are not available")
		return
	}
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = store.ScopeOrg
	}
	if !validScope(scope) {
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>"))
		return
	}
	repo := ""
	if scope != store.ScopeOrg {
		repo = scope[len("repo:"):]
	}
	mcp := s.d.Config.Snapshot(repo).MCP
	servers := mcp.Servers
	names := make([]string, 0, len(servers))
	for n := range servers {
		names = append(names, n)
	}
	slices.Sort(names)
	rows := make([]serverRow, len(names))
	base := func(i int) serverRow {
		n := names[i]
		srv := servers[n]
		return serverRow{Name: n, URL: srv.URL, Command: srv.Command,
			ToolsAllowed: nonNil(srv.Tools), Skills: nonNil(srv.Skills), Login: serverLogin{Kind: srv.LoginKind()}}
	}
	s.forEach(len(names), func(i int) {
		n := names[i]
		srv := servers[n]
		row := base(i)
		if k := row.Login.Kind; k == "oauth" || k == "client_credentials" {
			// The stored row and the entry, compared: nothing is dialled
			// for it. Its error was logged by mcplogin.
			if st, err := s.d.Logins.State(r.Context(), mcp.LoginScope(n, repo), n, srv); err == nil {
				row.Login.Status = st.Status
			}
		}
		if srv.URL != "" {
			ctx, cancel := context.WithTimeout(r.Context(), probeTimeout)
			defer cancel()
			// The login of the scope the entry signs in with, resolved by
			// the server's one resolver, as sessions and doctor resolve it.
			p := doctor.MCPProbe{Boot: s.d.Boot, Logins: s.d.Logins, Scope: mcp.LoginScope(n, repo)}
			tools, failed := listMCPTools(ctx, p, n, srv)
			if failed != "" {
				row.Error = failed
			} else {
				row.Live = make([]liveTool, 0, min(len(tools), maxLiveTools))
				for _, t := range tools[:min(len(tools), maxLiveTools)] {
					row.Live = append(row.Live, liveTool{Name: t.Name, Description: clipText(t.Description, maxLiveDescription),
						ReadOnly: t.ReadOnly != nil && *t.ReadOnly, Destructive: t.Destructive != nil && *t.Destructive})
				}
			}
		}
		rows[i] = row
	}, func(i int) {
		row := base(i)
		row.Error = doctor.Unexpected
		rows[i] = row
	})
	writeJSON(w, http.StatusOK, rows)
}
