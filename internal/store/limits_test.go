package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

func TestCapsPerson(t *testing.T) {
	caps := store.Caps{People: map[string]int{"bo@acme.test": 1, "cy@acme.test": 0}, PersonDefault: 2}
	assert.False(t, caps.None())
	counts := []store.RunningCount{{Repo: "github/acme/api", Trigger: "mention", Person: "bo@acme.test", N: 1},
		{Repo: "github/acme/api", Trigger: "mention", Person: "ana@acme.test", N: 2},
		{Repo: "github/acme/web", Trigger: "mention", Person: "cy@acme.test", N: 5},
		{Repo: "github/acme/web", Trigger: "schedule", Person: "", N: 9}}
	_, _, people := caps.Blocked(counts)
	assert.Equal(t, []string{"ana@acme.test", "bo@acme.test"}, people, "bo is at his cap, ana at the default; cy's empty entry exempts her")
	r := caps.Tally(counts)
	h := caps.Hold("github/acme/api", "mention", "bo@acme.test", r)
	require.NotNil(t, h)
	assert.Equal(t, "person", h.Scope)
	assert.Equal(t, "its requester's running-session limit", h.String())
	assert.Nil(t, caps.Hold("github/acme/web", "schedule", "", r), "a session without a person is never held by a person cap")
	assert.True(t, store.Caps{People: map[string]int{"cy@acme.test": 0}}.None(), "an exemption alone caps nothing")
}

func TestCountRunningByPerson(t *testing.T) {
	counts := store.CountRunning([]store.Session{
		{Status: store.SessionRunning, Repo: "a", Trigger: "mention", Person: "bo@acme.test"},
		{Status: store.SessionRunning, Repo: "a", Trigger: "mention", Person: "ana@acme.test"},
		{Status: store.SessionRunning, Repo: "a", Trigger: "mention", Person: "bo@acme.test"},
		{Status: store.SessionQueued, Repo: "a", Trigger: "mention", Person: "bo@acme.test"},
	})
	assert.Equal(t, []store.RunningCount{
		{Repo: "a", Trigger: "mention", Person: "ana@acme.test", N: 1},
		{Repo: "a", Trigger: "mention", Person: "bo@acme.test", N: 2},
	}, counts)
	_, _, people := store.Caps{}.Blocked(counts)
	assert.NotNil(t, people, "no slice is nil: person = ANY(NULL) would match nothing")
	assert.Empty(t, people)
}
