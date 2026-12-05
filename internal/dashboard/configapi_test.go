package dashboard_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A write that names the revision it was made from is refused when another
// one was activated since; a write without one goes through, as the
// dashboard's do.
func TestPutConfigWithABaseRevision(t *testing.T) {
	e := newEnv(t, nil)
	const path = "/api/v1/config/object?object=settings/limits"
	var got struct {
		Revision struct {
			ID      string         `json:"id"`
			Content map[string]any `json:"content"`
		} `json:"revision"`
		Changed bool `json:"changed"`
	}
	require.Equal(t, http.StatusOK, e.call(adminTok, "GET", path, nil, &got))
	base := got.Revision.ID
	require.NotEmpty(t, base)

	first := map[string]any{"content": map[string]any{"skills": map[string]any{"fix-bug": map[string]any{"per_day_usd": 4}}},
		"base_revision": base, "message": "first"}
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", path, first, &got))
	assert.True(t, got.Changed)

	stale := map[string]any{"content": map[string]any{"skills": map[string]any{"fix-bug": map[string]any{"per_day_usd": 9}}},
		"base_revision": base, "message": "stale"}
	var refused map[string]any
	assert.Equal(t, http.StatusConflict, e.call(adminTok, "PUT", path, stale, &refused))
	assert.Equal(t, "it changed since you loaded it: reload and try again", refused["error"])
	require.Equal(t, http.StatusOK, e.call(adminTok, "GET", path, nil, &got))
	assert.Equal(t, map[string]any{"fix-bug": map[string]any{"per_day_usd": float64(4)}}, got.Revision.Content["skills"],
		"the first change stands")

	plain := map[string]any{"content": map[string]any{"skills": map[string]any{"fix-bug": map[string]any{"per_day_usd": 5}}}}
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", path, plain, &got), "without base_revision the last writer wins, as before")
	assert.True(t, got.Changed)
}
