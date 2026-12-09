package doctor

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// maxApprovedChecked bounds the approved proposals looked at: a proposal
// waits for its pull request for a few weeks at most, and one scope has one
// open proposal.
const maxApprovedChecked = 500

// checkKnowledge reports on settings/knowledge, for the install ("knowledge")
// and for each enabled repository's own findings ("knowledge <repo>"), the
// install's lines first and then the repositories by ID.
//
//   - Fail: a curate source that is not a url server of its scope, or that
//     names a tool its server's entry does not offer (the org's sources are
//     read against the org's servers, a repository's against the servers its
//     sessions see). The curator reads its sources live and skips such a
//     source at the pass with a reason; this tells the admin before.
//   - Warn: a curate source that lists no tools (the curator gets every
//     tool of its server's entry); curation on with no notify; curation on
//     anywhere with no embedder; a notify whose chat surface is not
//     configured; git pull_request on a repository whose forge is not
//     configured; an approved proposal older than its scope's expire; the
//     proposals that could not be read.
//   - OK: how many scopes are curated, or that curation is off and flags
//     are recorded, and that flags are off.
//
// A repository's line is left out when the org's says the same about a
// value the repository inherits. A detail holds kōjō's own words and
// names from configuration, cleaned; a forge's, a server's or the store's
// error text goes to the log.
func checkKnowledge(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil {
		add("knowledge", Skip, "no configuration loaded: settings/knowledge was not checked")
		return
	}
	orgK := d.Config.Knowledge("")
	scopes := d.Config.CurateScopes()
	repos := enabledRepos(d)

	// Approved proposals wait for their pull requests; the ones past their
	// scope's expire are named on that scope's line.
	late := map[string][]string{}
	unread := false
	if d.Store != nil {
		list, err := d.Store.ListCurations(ctx, store.CurationFilter{Status: store.CurationApproved, Limit: maxApprovedChecked})
		if err != nil {
			slog.Warn("doctor: listing curator proposals failed", "error", clip(err.Error()))
			unread = true
		}
		now := time.Now()
		for _, c := range list {
			repo := ""
			if r, ok := strings.CutPrefix(c.Scope, "repo:"); ok {
				repo = r
			}
			// UpdatedAt of an approved proposal is when it was approved.
			if now.Sub(c.UpdatedAt) > d.Config.Knowledge(repo).Curate.ExpireOrDefault() {
				late[c.Scope] = append(late[c.Scope], clip(c.ID))
			}
		}
	}
	lateLines := func(name, scope string) {
		for _, id := range late[scope] {
			add(name, Warn, "the proposal %s was approved more than its scope's expire ago and its pull request is still open: merge or close it", id)
		}
	}

	// The install.
	for _, err := range orgK.CheckSources(d.Config.Snapshot("").MCP) {
		add("knowledge", Fail, "%s", clip(err.Error()))
	}
	sourcesWithoutTools("knowledge", orgK, d.Config.Snapshot("").MCP, add)
	if orgK.Curate.On() {
		curateWarnings(d, "knowledge", orgK.Curate, add)
	}
	if len(scopes) > 0 && d.Boot != nil && d.Boot.Models.Embedder == nil {
		add("knowledge", Warn, "curation is on and no embedder is configured: near duplicates are found by text only")
	}
	lateLines("knowledge", store.ScopeOrg)
	if unread {
		add("knowledge", Warn, "the proposals could not be read: approved proposals past their expire were not looked for (see the server log)")
	}
	if len(scopes) == 0 {
		if orgK.FlagsOn() {
			add("knowledge", OK, "curation is off; flags are recorded")
		} else {
			add("knowledge", OK, "curation is off")
		}
	} else {
		add("knowledge", OK, "%d scope(s) curated", len(scopes))
	}
	if !orgK.FlagsOn() {
		add("knowledge", OK, "flags are off")
	}

	// Each enabled repository's own findings.
	for _, id := range repos {
		name := "knowledge " + clip(id)
		k := d.Config.Knowledge(id)
		for _, err := range k.CheckSources(d.Config.Snapshot(id).MCP) {
			add(name, Fail, "%s", clip(err.Error()))
		}
		sourcesWithoutTools(name, k, d.Config.Snapshot(id).MCP, add)
		// The curate keys a repository takes from the org were said at the
		// install's line.
		if k.Curate.On() && (!orgK.Curate.On() || orgK.Curate.Notify != k.Curate.Notify) {
			curateWarnings(d, name, k.Curate, add)
		}
		if k.GitPR() {
			if r, err := skills.ParseRepoID(id); err == nil {
				if _, ok := d.Forges[r.Forge]; !ok {
					add(name, Warn, "git is pull_request and the forge %s is not configured: an approved proposal cannot open its pull request", clip(r.Forge))
				}
			}
		}
		lateLines(name, store.RepoScope(id))
	}
}

// sourcesWithoutTools warns about each source of a scope (its own: sources
// are not inherited) that lists no tools and names a url server of the
// scope: the curator is given every tool that server's entry offers. A
// source that names no url server fails in CheckSources instead.
func sourcesWithoutTools(name string, k config.KnowledgeSettings, servers config.MCPSettings, add func(name, status, format string, a ...any)) {
	for _, src := range k.Curate.Sources {
		if len(src.Tools) > 0 || servers.Servers[src.Server].URL == "" {
			continue
		}
		add(name, Warn, "the source %s lists no tools: the curator is given every tool the server's entry in settings/mcp offers, "+
			"write tools included, and calls them unattended on text outsiders can shape; a tools list of read tools keeps it to reading",
			clip(src.Server))
	}
}

// curateWarnings is a scope's notify findings: none set, or a chat surface
// this install does not have.
func curateWarnings(d Deps, name string, c config.CurateSettings, add func(name, status, format string, a ...any)) {
	if c.Notify == "" {
		add(name, Warn, "curation is on and notify is not set: nobody is told when a proposal waits")
		return
	}
	if surface := notifySurface(c.Notify, d.Chats); d.Chats[surface] == nil {
		add(name, Warn, "curate.notify names the chat surface %s, which is not configured: nobody is told when a proposal waits", clip(surface))
	}
}

// notifySurface is the chat surface a notify value goes to, read as the
// curator reads it (core's notifyTarget): "surface:channel" names the
// surface when it is a configured one, a bare channel goes to the only
// configured surface, and otherwise to Slack.
func notifySurface(notify string, chats map[string]chat.Adapter) string {
	if name, rest, ok := strings.Cut(notify, ":"); ok {
		if _, known := chats[name]; known && rest != "" {
			return name
		}
	}
	if len(chats) == 1 {
		for name := range chats {
			return name
		}
	}
	return "slack"
}
