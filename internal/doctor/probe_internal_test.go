package doctor

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Doctor asks the engines and the MCP servers in goroutines of their own.
// A check that panics there is not caught by whoever called doctor (net/http
// for GET /api/v1/doctor), so it used to end the process. It fails its own
// line in fixed words, every other line is reported, and the panic goes to
// the log with its stack.
func TestAProbeThatPanicsFailsItsLineOnly(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	const secret = "sk-in-the-panic-0123456789"
	entries := []probed[string]{
		{"mcp one", "one", "a"},
		{"mcp two", "two", "b"},
		{"mcp two forgejo/acme/api", "two", "b"}, // the same entry: its result is reused
		{"mcp three", "three", "c"},
	}
	type line struct{ name, status, detail string }
	var got []line
	probeEach(entries, func(name string, _ string) (string, string) {
		if name == "two" {
			panic("boom: " + secret)
		}
		return OK, "connected"
	}, func(name, status, format string, a ...any) {
		require.Equal(t, "%s", format)
		got = append(got, line{name, status, a[0].(string)})
	})

	assert.Equal(t, []line{
		{"mcp one", OK, "connected"},
		{"mcp two", Fail, Unexpected},
		{"mcp two forgejo/acme/api", Fail, Unexpected},
		{"mcp three", OK, "connected"},
	}, got)
	assert.Equal(t, "the check failed unexpectedly: see the server log", Unexpected)
	assert.Contains(t, log.String(), "a check panicked")
	assert.Contains(t, log.String(), "mcp two")
	assert.Contains(t, log.String(), "probe_internal_test.go", "with the stack")
}
