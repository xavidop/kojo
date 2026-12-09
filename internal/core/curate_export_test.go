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

// CurateSourceCalls bounds the source calls of one pass, and
// CurateSourceBytes what their results give the model together.
const (
	CurateSourceCalls = curateSourceCalls
	CurateSourceBytes = curateSourceBytes
)

// CurateURLBytes bounds an add's url.
const CurateURLBytes = curateURLBytes

// LinksIn is the http and https links of a source's result.
func LinksIn(text string) []string { return linksIn(text) }

// TrimLink takes off the end of a link what prose puts after one, and
// reports false for a link longer than CurateURLBytes once trimmed.
func TrimLink(s string) (string, bool) { return trimLink(s) }

// CurateSearch is the curator's memory_search for scope.
func (e *Engine) CurateSearch(ctx context.Context, scope, query string) (any, error) {
	in, _ := json.Marshal(map[string]string{"query": query})
	return e.curateSearch(ctx, scope, in)
}

// CurateEmbedTimeout is the deadline of the embedding after an approval;
// SetCurateEmbedTimeout shortens it.
func (e *Engine) CurateEmbedTimeout() time.Duration     { return e.embedDeadline() }
func (e *Engine) SetCurateEmbedTimeout(d time.Duration) { e.embedTimeout = d }

// SetKnowledgeEndedTimeout shortens the deadline of what kōjō says on the
// pull request of a proposal that ended.
func (e *Engine) SetKnowledgeEndedTimeout(d time.Duration) { e.endedWordTimeout = d }

// MemorySearch is what a subagent's memory_search searches in a session on
// repo that has no person: the team memory of the repository and of the
// organization.
func (e *Engine) MemorySearch(ctx context.Context, repo, query string) ([]store.Memory, error) {
	r := &run{e: e, ses: &store.Session{Repo: repo}, snap: e.Config.Snapshot(repo)}
	return r.searchMemory(ctx, query, 5)
}

// CheckFiles checks the file operations of a proposal in git mode against
// the files it was written against.
func CheckFiles(base map[string]string, ops []store.CurationOp) ([]store.CurationOp, []string) {
	return checkFiles(base, ops)
}

// CurateSourcesParagraph is what the curator's system text gains when a
// source's tool is offered.
func CurateSourcesParagraph() string { return curateSourcesText }
