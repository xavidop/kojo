package core_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// Naming an engine is an operator's choice: an untrusted request is refused
// at intake and the refusal is audited, and an unknown engine is refused too.
func TestUntrustedIgnoresEngine(t *testing.T) {
	h := newHarness(t, cliRecordings, nil, nil)
	ctx := context.Background()

	_, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Text: "x", Engine: "codex", Actor: store.Actor{ID: "eve"}})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "engine_untrusted")
	entries, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "request.reject"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Contains(t, string(entries[0].Detail), `"engine":"codex"`)

	_, err = h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Text: "x", Engine: "nope", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), `engine "nope"`)

	ses, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Text: "x", Engine: "codex", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err, "a trusted request may name an engine that is not configured: the skill fails with the reason")
	assert.Equal(t, "codex", ses.Request.Engine)
}
