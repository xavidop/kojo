package e2b

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(envelope([]byte(`{"a":1}`)))
	stream.Write(envelope(nil))
	last := envelope([]byte(`{}`))
	last[0] = flagEndStream
	stream.Write(last)

	flags, data, err := readEnvelope(&stream)
	require.NoError(t, err)
	assert.Equal(t, byte(0), flags)
	assert.JSONEq(t, `{"a":1}`, string(data))

	_, data, err = readEnvelope(&stream)
	require.NoError(t, err)
	assert.Empty(t, data)

	flags, data, err = readEnvelope(&stream)
	require.NoError(t, err)
	assert.Equal(t, byte(flagEndStream), flags)
	assert.Equal(t, "{}", string(data))

	_, _, err = readEnvelope(&stream)
	assert.ErrorIs(t, err, io.EOF, "the end between two messages is a clean end")
}

func TestReadEnvelopeRejectsWhatIsNotAMessage(t *testing.T) {
	// A message cut off in the middle.
	cut := envelope([]byte(`{"a":1}`))
	_, _, err := readEnvelope(bytes.NewReader(cut[:len(cut)-2]))
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)

	// A length no process event has: an HTML error page read as a stream.
	_, _, err = readEnvelope(strings.NewReader("<html>bad gateway</html>"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "larger than the driver accepts")
}

func TestExitCodeOf(t *testing.T) {
	tests := []struct {
		name string
		end  *processEnd
		want int
	}{
		{"clean exit, zero fields left out", &processEnd{Exited: true, Status: "exit status 0"}, 0},
		{"exit code", &processEnd{Exited: true, ExitCode: 42, Status: "exit status 42"}, 42},
		{"killed", &processEnd{ExitCode: -1, Status: "signal: killed"}, 137},
		{"terminated", &processEnd{ExitCode: -1, Status: "signal: terminated"}, 143},
		{"interrupted", &processEnd{ExitCode: -1, Status: "signal: interrupt"}, 130},
		{"signal reported as 128+n", &processEnd{ExitCode: 137}, 137},
		{"an envd that does not set exited", &processEnd{Status: "exit status 0"}, 0},
		{"no end event", nil, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, exitCodeOf(tt.end))
		})
	}
}

func TestVersionLess(t *testing.T) {
	assert.True(t, versionLess("0.3.9", "0.4.0"))
	assert.True(t, versionLess("0.1", "0.4.0"))
	assert.True(t, versionLess("v0.3.0-rc1", "0.4.0"))
	assert.False(t, versionLess("0.4.0", "0.4.0"))
	assert.False(t, versionLess("0.12.1", "0.4.0"), "versions compare by number, not as text")
	assert.False(t, versionLess("1.0.0", "0.4.0"))
	assert.False(t, versionLess("", "0.4.0"), "an unknown version is taken to be a current one")
	assert.False(t, versionLess("cube-envd", "0.4.0"))
}

func TestLockedDown(t *testing.T) {
	no, yes := false, true
	allow := []string{"203.0.113.7"}
	tests := []struct {
		name   string
		info   sandboxInfo
		want   bool
		reason string
	}{
		{"deny all and the proxy allowed", sandboxInfo{Network: &networkConfig{AllowOut: []string{"203.0.113.7"}, DenyOut: []string{allTraffic}}}, true, ""},
		{"the address as a /32", sandboxInfo{Network: &networkConfig{AllowOut: []string{"203.0.113.7/32"}, DenyOut: []string{allTraffic}}}, true, ""},
		{"internet access off instead of a deny rule", sandboxInfo{AllowInternetAccess: &no, Network: &networkConfig{AllowOut: []string{"203.0.113.7"}}}, true, ""},
		{"nothing reported", sandboxInfo{}, false, "did not confirm"},
		{"internet access on", sandboxInfo{AllowInternetAccess: &yes, Network: &networkConfig{AllowOut: []string{"203.0.113.7"}}}, false, "did not confirm"},
		{"only part of the range denied", sandboxInfo{Network: &networkConfig{AllowOut: []string{"203.0.113.7"}, DenyOut: []string{"10.0.0.0/8"}}}, false, "did not confirm"},
		{"another address allowed", sandboxInfo{Network: &networkConfig{AllowOut: []string{"198.51.100.1"}, DenyOut: []string{allTraffic}}}, false, "allow list"},
		{"more than the proxy allowed", sandboxInfo{Network: &networkConfig{AllowOut: []string{"203.0.113.7", "example.com"}, DenyOut: []string{allTraffic}}}, false, "allow list"},
		{"closed without the proxy", sandboxInfo{AllowInternetAccess: &no}, false, "allow list"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reason := lockedDown(tt.info, allow)
			assert.Equal(t, tt.want, ok)
			if tt.reason != "" {
				assert.Contains(t, reason, tt.reason)
			}
		})
	}
}

func TestSeconds(t *testing.T) {
	assert.Equal(t, int32(1), seconds(0))
	assert.Equal(t, int32(1), seconds(200*time.Millisecond))
	assert.Equal(t, int32(2), seconds(1001*time.Millisecond), "a sandbox never gets less than was asked for")
	assert.Equal(t, int32(14400), seconds(4*time.Hour))
	assert.Equal(t, int32(1<<31-1), seconds(200*365*24*time.Hour))
}

func TestListQuery(t *testing.T) {
	q := listQuery(map[string]string{MetaManaged: managedValue, "k": "a b&c"}, []string{stateRunning, statePaused}, "next")
	assert.Equal(t, "running,paused", q.Get("state"))
	assert.Equal(t, "100", q.Get("limit"))
	assert.Equal(t, "next", q.Get("nextToken"))
	// The filter is a query string of its own, so a value's & and spaces
	// survive being one parameter.
	filter, err := url.ParseQuery(q.Get("metadata"))
	require.NoError(t, err)
	assert.Equal(t, managedValue, filter.Get(MetaManaged))
	assert.Equal(t, "a b&c", filter.Get("k"))

	assert.Empty(t, listQuery(nil, nil, "").Get("metadata"))
}

func TestReadStatusError(t *testing.T) {
	answer := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
	}
	tests := []struct {
		name      string
		resp      *http.Response
		message   string
		errorCode string
	}{
		{"the control API's error", answer(400, `{"code":400,"message":"Timeout cannot be greater than 1 hours"}`), "Timeout cannot be greater than 1 hours", ""},
		{"with a semantic code", answer(503, `{"code":503,"message":"no capacity","error_code":"sandbox_capacity_unavailable"}`), "no capacity", "sandbox_capacity_unavailable"},
		{"a Connect error", answer(404, `{"code":"not_found","message":"process with pid 7 not found"}`), "process with pid 7 not found", "not_found"},
		{"the sandbox proxy", answer(502, `{"sandboxId":"iabc","message":"The sandbox was not found","code":502}`), "The sandbox was not found", ""},
		{"plain text", answer(404, "404 page not found\n"), "404 page not found", ""},
		{"a page for a browser", answer(502, "<html><body>Bad Gateway</body></html>"), "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := readStatusError("op", tt.resp)
			var se *statusError
			require.ErrorAs(t, err, &se)
			assert.Equal(t, tt.resp.StatusCode, se.Status)
			assert.Equal(t, tt.message, se.Message)
			assert.Equal(t, tt.errorCode, se.ErrorCode)
			assert.Equal(t, tt.resp.StatusCode, statusOf(err))
			assert.Equal(t, tt.errorCode, rpcCode(err))
			assert.Contains(t, err.Error(), "op")
		})
	}
	assert.Zero(t, statusOf(io.EOF))
	assert.Equal(t, "unavailable", rpcCode(&rpcError{Code: codeUnavailable}))
}

func TestWrapArgv(t *testing.T) {
	argv := []string{"printf", "%s", "a b", "$HOME"}

	p := wrapArgv("", argv)
	assert.Equal(t, shell, p.Cmd)
	assert.Equal(t, []string{"-c", noStdinScript, "kojo-exec", "printf", "%s", "a b", "$HOME"}, p.Args,
		"the command travels as arguments: the script never sees it as text")

	p = wrapArgv("/tmp/kojo-stdin-abc", argv)
	assert.Equal(t, []string{"-c", stdinScript, "/tmp/kojo-stdin-abc", "printf", "%s", "a b", "$HOME"}, p.Args)
}

func TestCredentialVar(t *testing.T) {
	assert.Equal(t, "KOJO_CRED_GITHUB", credentialVar("github"))
	assert.Equal(t, "KOJO_CRED_MY_FORGE_2", credentialVar("my-forge.2"))
}

func TestCapBufferKeepsBothEnds(t *testing.T) {
	b := newCapBuffer(128)
	_, _ = b.Write([]byte("HEAD-"))
	_, _ = b.Write(bytes.Repeat([]byte("x"), 500))
	_, _ = b.Write([]byte("-TAIL"))
	got := b.String()
	assert.LessOrEqual(t, len(got), 128, "the cap is hard, the marker included")
	assert.True(t, strings.HasPrefix(got, "HEAD-"))
	assert.True(t, strings.HasSuffix(got, "-TAIL"))
	assert.Contains(t, got, "bytes dropped")

	small := newCapBuffer(64)
	_, _ = small.Write([]byte("short"))
	assert.Equal(t, "short", small.String())
}
