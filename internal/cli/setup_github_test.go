package cli_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/surfaces/github"
)

// TestManifestServerAnswersItsOwnAddressOnly covers the local server of
// kojo setup github. A web page whose name its owner rebinds to 127.0.0.1
// reaches that server from the user's browser as same-origin, so the Host
// header is the server's only sign of who is asking: the page that holds
// the flow's state, and the callback that turns a code into the app kōjō
// will act as, answer requests made to the server's own address only.
func TestManifestServerAnswersItsOwnAddressOnly(t *testing.T) {
	const local, state = "127.0.0.1:41234", "0123456789abcdef0123456789abcdef"
	var codes []string
	exchange := func(_ context.Context, code string) (*github.AppCredentials, error) {
		codes = append(codes, code)
		return &github.AppCredentials{AppID: "1"}, nil
	}
	done := make(chan cli.ManifestResult, 1)
	h := cli.ManifestHandler(local, state, "https://github.com/settings/apps/new?state="+state, []byte(`{"name":"kojo"}`), exchange, done)
	get := func(host, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	for _, host := range []string{"attacker.example:41234", "localhost.attacker.example:41234", "127.0.0.1:41235", ""} {
		rec := get(host, "/")
		assert.Equal(t, http.StatusMisdirectedRequest, rec.Code, host)
		assert.NotContains(t, rec.Body.String(), state, host)
		rec = get(host, "/callback?state="+state+"&code=attackers-code")
		assert.Equal(t, http.StatusMisdirectedRequest, rec.Code, host)
	}
	assert.Empty(t, codes, "no code was exchanged for a request to another name")

	rec := get(local, "/")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), state)
	assert.Equal(t, http.StatusBadRequest, get(local, "/callback?state=guess&code=c").Code)
	assert.Empty(t, codes)
	assert.Equal(t, http.StatusOK, get(local, "/callback?state="+state+"&code=the-code").Code)
	require.Equal(t, []string{"the-code"}, codes)
	res := <-done
	require.NoError(t, res.Err)
	assert.Equal(t, "1", res.Creds.AppID)
}
