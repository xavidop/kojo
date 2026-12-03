package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/asana"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
	"github.com/xavidop/kojo/internal/surfaces/tracker/trackertest"
)

func TestTrackerWebhooks(t *testing.T) {
	ctx := context.Background()
	a, _, repo := newApp(t)
	lin := trackertest.New("linear")
	as, err := asana.New(config.Asana{Token: "asana-token"})
	require.NoError(t, err)
	a.Trackers = map[string]tracker.Tracker{"linear": lin, "asana": as}
	a.Engine.Trackers = a.Trackers
	_, err = a.Config.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		repo.String(): {Enabled: true, Tickets: []config.TicketSource{{Tracker: "linear", Team: "ENG"}}}}}, "test", "")
	require.NoError(t, err)
	_, err = a.Config.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{"ana@acme.test": {config.RoleOperator}}}, "test", "")
	require.NoError(t, err)
	h, err := a.Handler(ctx)
	require.NoError(t, err)
	post := func(path string, body []byte, header http.Header) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		for k, v := range header {
			r.Header[k] = v
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	signed := func(evs ...tracker.Event) ([]byte, http.Header) {
		b, err := json.Marshal(evs)
		require.NoError(t, err)
		return b, http.Header{trackertest.SignatureHeader: {lin.Sign(b)}}
	}

	mapped := lin.AddTicket(tracker.Ticket{Key: "ENG-1", Title: "fix the build", Team: "ENG"})
	body, hdr := signed(tracker.Event{Kind: tracker.EventAssigned, TicketID: mapped, DeliveryID: "d-1",
		Actor: tracker.Person{ID: "u1", Name: "Ana", Email: "ana@acme.test"}})
	rec := post("/webhooks/linear", body, hdr)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "accepted")
	list, err := a.Store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "linear", list[0].Surface)
	assert.Equal(t, repo.String(), list[0].Repo)
	assert.True(t, list[0].Request.Actor.Trusted)

	// A ticket that maps to nothing is a delivery handled: 200, so the
	// tracker neither retries nor disables the webhook.
	unmapped := lin.AddTicket(tracker.Ticket{Key: "OPS-1", Title: "x", Team: "OPS"})
	body, hdr = signed(tracker.Event{Kind: tracker.EventAssigned, TicketID: unmapped, DeliveryID: "d-2"})
	rec = post("/webhooks/linear", body, hdr)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "maps to no repository")

	// A delivery that does not verify is refused.
	rec = post("/webhooks/linear", body, http.Header{trackertest.SignatureHeader: {"00"}})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	list, err = a.Store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 1)

	// Asana's handshake is answered with its own secret.
	rec = post("/webhooks/asana", nil, http.Header{asana.HookSecretHeader: {"b537207f20cbfa02"}})
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "b537207f20cbfa02", rec.Header().Get(asana.HookSecretHeader))
	assert.Equal(t, http.StatusMethodNotAllowed, post("/webhooks/jira", []byte("{}"), nil).Code, "a tracker that is not configured has no endpoint")
}
