package dashboard_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

func TestListSessionsCanLeaveOutTriggers(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	for _, kind := range []string{store.KindManual, store.KindEval, store.KindSkillTest} {
		_, err := e.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: kind, Text: kind, Actor: store.Actor{ID: "ana", Trusted: true}})
		require.NoError(t, err)
	}
	triggers := func(query string) []string {
		var out struct {
			Sessions []store.Session `json:"sessions"`
		}
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions"+query, nil, &out))
		var got []string
		for _, s := range out.Sessions {
			got = append(got, s.Trigger)
		}
		return got
	}
	assert.ElementsMatch(t, []string{"manual", "eval", "skill_test"}, triggers(""), "the API lists every session by default")
	assert.ElementsMatch(t, []string{"manual", "skill_test"}, triggers("?exclude_trigger=eval"))
	assert.ElementsMatch(t, []string{"manual"}, triggers("?exclude_trigger=eval,skill_test"))
	assert.ElementsMatch(t, []string{"manual"}, triggers("?exclude_trigger=eval&exclude_trigger=skill_test"))
}
