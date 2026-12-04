package sentrymock_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/sentry"
	"github.com/xavidop/kojo/test/sentrymock"
)

// source is kōjō's Sentry source pointed at the mock.
func source(t *testing.T, baseURL, org, token string) *sentry.Source {
	t.Helper()
	s, err := sentry.New(config.Sentry{BaseURL: baseURL, Org: org, ClientSecret: "unused", Token: token})
	require.NoError(t, err)
	return s
}

// TestKojoReadsTheMock: what kōjō's Sentry source reads from the mock is
// what it reads from Sentry: the organization answers, and an issue has a
// short ID, a link, a status and counts.
func TestKojoReadsTheMock(t *testing.T) {
	t.Parallel()
	mock := sentrymock.New(sentrymock.Options{Org: "test-org", Token: "tok"})
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)

	src := source(t, srv.URL, "test-org", "tok")
	require.NoError(t, src.Check(context.Background()))

	a := alerts.Alert{IssueID: "1117540176"}
	require.NoError(t, src.Enrich(context.Background(), &a))
	assert.Equal(t, "E2E-1117540176", a.ShortID)
	assert.Equal(t, alerts.StatusUnresolved, a.Status)
	assert.Equal(t, 3, a.Count)
	assert.Equal(t, 2, a.Users)
	assert.True(t, a.FirstSeen.Before(a.LastSeen))
	assert.Equal(t, srv.URL+"/organizations/test-org/issues/1117540176/", a.URL)
	assert.Equal(t, 1, mock.Reads("1117540176"))
	assert.Zero(t, mock.Reads("2"))
}

func TestPrefix(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(sentrymock.New(sentrymock.Options{Org: "o", ShortIDPrefix: "FRONT-"}))
	t.Cleanup(srv.Close)
	a := alerts.Alert{IssueID: "7"}
	require.NoError(t, source(t, srv.URL, "o", "any").Enrich(context.Background(), &a))
	assert.Equal(t, "FRONT-7", a.ShortID, "without a token, any token is answered")
}

// TestRefusals: another token, another organization or an ID that is not
// a number get Sentry's answers, which kōjō reports.
func TestRefusals(t *testing.T) {
	t.Parallel()
	mock := sentrymock.New(sentrymock.Options{Org: "test-org", Token: "tok"})
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)

	err := source(t, srv.URL, "test-org", "wrong").Check(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refused")

	err = source(t, srv.URL, "other-org", "tok").Enrich(context.Background(), &alerts.Alert{IssueID: "1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")

	for _, path := range []string{"/api/0/organizations/test-org/issues/abc/", "/api/0/organizations/test-org/issues//"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, path)
	}

	resp, err := srv.Client().Get(srv.URL + "/healthz")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}
