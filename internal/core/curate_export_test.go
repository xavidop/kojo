package core

import (
	"context"
	"encoding/json"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// CuratePurpose is the model purpose of the curator's calls.
const CuratePurpose = purposeCurate

// MaxCurateTurns bounds the model turns of one pass.
const MaxCurateTurns = maxCurateTurns

// FlagTTL is how long a flag stays open before it expires.
const FlagTTL = flagTTL

// CurateLastTurn and CurateReminder are what the curator is told on its
// last turn and after an answer without a tool.
const (
	CurateLastTurn = curateLastTurn
	CurateReminder = curateReminder
)

// CurateSystem is the curator's system text.
func CurateSystem(git, sources bool) string { return curateSystem(git, sources) }

// CurateSourceCalls bounds the source calls of one pass.
const CurateSourceCalls = curateSourceCalls

// LinksIn is the http and https links of a source's result.
func LinksIn(text string) []string { return linksIn(text) }

// CurateSearch is the curator's memory_search for scope.
func (e *Engine) CurateSearch(ctx context.Context, scope, query string) (any, error) {
	in, _ := json.Marshal(map[string]string{"query": query})
	return e.curateSearch(ctx, scope, in)
}

// CurateEmbedTimeout is the deadline of the embedding after an approval;
// SetCurateEmbedTimeout shortens it.
func (e *Engine) CurateEmbedTimeout() time.Duration     { return e.embedDeadline() }
func (e *Engine) SetCurateEmbedTimeout(d time.Duration) { e.embedTimeout = d }

// MemorySearch is what a subagent's memory_search searches in a session on
// repo that has no person: the team memory of the repository and of the
// organization.
func (e *Engine) MemorySearch(ctx context.Context, repo, query string) ([]store.Memory, error) {
	r := &run{e: e, ses: &store.Session{Repo: repo}, snap: e.Config.Snapshot(repo)}
	return r.searchMemory(ctx, query, 5)
}
