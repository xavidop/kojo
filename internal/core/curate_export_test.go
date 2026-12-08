package core

import (
	"context"
	"encoding/json"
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

// CurateSearch is the curator's memory_search for scope.
func (e *Engine) CurateSearch(ctx context.Context, scope, query string) (any, error) {
	in, _ := json.Marshal(map[string]string{"query": query})
	return e.curateSearch(ctx, scope, in)
}
