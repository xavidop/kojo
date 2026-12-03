package doctor_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
	"github.com/xavidop/kojo/internal/surfaces/tracker/trackertest"
)

// refused is a tracker whose credentials do not work.
type refused struct{ *trackertest.Fake }

func (refused) Check(context.Context) error { return errors.New("the API key was refused") }

func TestTrackerChecks(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	cfg := config.NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, cfg.Load(ctx))
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		"forgejo/acme/api": {Enabled: true, Tickets: []config.TicketSource{{Tracker: "linear", Team: "ENG"}}},
		"forgejo/acme/old": {Enabled: false, Tickets: []config.TicketSource{{Tracker: "jira", Project: "OLD"}}},
	}}, "test", "")
	require.NoError(t, err)

	r := doctor.Run(ctx, doctor.Deps{Config: cfg, Trackers: map[string]tracker.Tracker{
		"linear": trackertest.New("linear"),
		"jira":   trackertest.New("jira"),
		"asana":  refused{trackertest.New("asana")},
	}})
	assert.Equal(t, doctor.OK, status(r, "tracker linear"))
	assert.Equal(t, doctor.Warn, status(r, "tracker jira"), "only a disabled repository takes its tickets")
	assert.Equal(t, doctor.Fail, status(r, "tracker asana"))
}
