package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
)

const reportPage = "<!doctype html>\n<html><head><title>r</title></head><body>the report of ses_1</body></html>\n"

func TestSessionsReport(t *testing.T) {
	var mu sync.Mutex
	var shared []map[string]any
	revoked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path != "/api/v1/sessions/ses_1/report":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		case r.Method == "GET":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(reportPage))
		case r.Method == "POST":
			in := map[string]any{}
			_ = json.NewDecoder(r.Body).Decode(&in)
			shared = append(shared, in)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"session":"ses_1","url":"https://kojo.test/r/AQKA4Nz","expires_at":"2027-01-02T10:00:00Z"}`))
		case r.Method == "DELETE":
			revoked++
			_, _ = w.Write([]byte(`{"session":"ses_1","revoked":true,"revocations":1}`))
		}
	}))
	defer srv.Close()
	base := []string{"--server", srv.URL, "--token", "t", "sessions", "report"}
	with := func(args ...string) []string { return append(append([]string{}, base...), args...) }

	// A link: the link alone on standard output.
	code, out, errOut := run(t, with("ses_1")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "https://kojo.test/r/AQKA4Nz\n", out)
	assert.Contains(t, errOut, "anyone with this link can read the report until")
	code, _, errOut = run(t, with("ses_1", "--ttl", "72h")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, []map[string]any{{}, {"ttl": "72h0m0s"}}, shared)

	// --html writes the page itself, byte for byte, into a private file,
	// even over one that everyone could read.
	file := filepath.Join(t.TempDir(), "report.html")
	require.NoError(t, os.WriteFile(file, []byte("old"), 0o644)) //nolint:gosec // the mode under test
	code, out, errOut = run(t, with("ses_1", "--html", file)...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "wrote the report of ses_1 to "+file)
	got, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, reportPage, string(got))
	st, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm(), "the file is as private as the link would be")
	code, out, _ = run(t, with("ses_1", "--html", "-")...)
	require.Equal(t, cli.ExitOK, code)
	assert.Equal(t, reportPage, out)
	assert.Len(t, shared, 2, "--html makes no link")

	code, out, errOut = run(t, with("ses_1", "--revoke")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "every link to the report of ses_1 made so far is revoked")
	assert.Equal(t, 1, revoked)

	for name, args := range map[string][]string{
		"--revoke with --html": with("ses_1", "--revoke", "--html", file),
		"--ttl with --html":    with("ses_1", "--ttl", "1h", "--html", file),
		"no session":           with(),
	} {
		code, _, _ := run(t, args...)
		assert.Equal(t, cli.ExitUsage, code, name)
	}
	code, _, _ = run(t, with("ses_missing")...)
	assert.Equal(t, cli.ExitFailed, code)
}
