package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serve starts a TLS server for s.
func serve(t *testing.T, s *sdk.Server) *httptest.Server {
	t.Helper()
	// A JSON answer, not a stream of events: the SDK bounds an event itself
	// and reads a JSON body whole.
	srv := httptest.NewUnstartedServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s },
		&sdk.StreamableHTTPOptions{JSONResponse: true}))
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func textResult(s string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: s}}}
}

// A call's arguments reach the server as they were written: they are checked
// to be one JSON object and passed on, not decoded into Go values and
// encoded again, which cost many times their size and rounded a number
// past 2^53.
func TestArgumentsAreSentAsWritten(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	calls := 0
	s.AddTool(&sdk.Tool{Name: "raw", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			calls++
			return textResult(string(req.Params.Arguments)), nil
		})
	c := dialTest(t, serve(t, s), Options{})

	res, err := c.Call(context.Background(), "raw", json.RawMessage(` {"id": 12345678901234567890, "n": 1.10}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":12345678901234567890,"n":1.10}`, res.Text)
	assert.Contains(t, res.Text, "12345678901234567890", "the number is the one written")
	assert.Contains(t, res.Text, "1.10")

	for _, empty := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(" null\n")} {
		_, err = c.Call(context.Background(), "raw", empty)
		require.NoError(t, err, "no arguments is allowed, written as nothing or as null")
	}
	assert.Equal(t, 4, calls)

	for _, args := range []string{`[1,2]`, `"x"`, `7`, `{"a":1} {"b":2}`, `{"a":`, `  `} {
		_, err := c.Call(context.Background(), "raw", json.RawMessage(args))
		require.Error(t, err, args)
		assert.Contains(t, err.Error(), "mcp call raw: the arguments are not a JSON object", args)
	}
	assert.Equal(t, 4, calls, "arguments that are not an object never reach the server")
}

// A server's answer is read up to a bound, as a command server's line is: a
// larger one is an error, not megabytes decoded to keep the first 64 KiB.
func TestAnAnswerOverTheBoundIsAnError(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "huge"}, func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
		return textResult(strings.Repeat("x", maxBody+1)), nil, nil
	})
	sdk.AddTool(s, &sdk.Tool{Name: "large"}, func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
		return textResult(strings.Repeat("x", 1<<20)), nil, nil
	})
	c := dialTest(t, serve(t, s), Options{})

	res, err := c.Call(context.Background(), "large", nil)
	require.NoError(t, err, "an answer under the bound is cut to MaxResult as before")
	assert.True(t, res.Truncated)

	_, err = c.Call(context.Background(), "huge", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the server's answer is over 16 MiB")
}

// A tool listing is bounded in all, across its pages.
func TestAToolListingOverTheBoundIsAnError(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, &sdk.ServerOptions{PageSize: 10})
	long := strings.Repeat("d", 64<<10)
	for i := range maxListing/(64<<10) + 2 {
		sdk.AddTool(s, &sdk.Tool{Name: fmt.Sprintf("t%03d", i), Description: long},
			func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
				return textResult("ok"), nil, nil
			})
	}
	c := dialTest(t, serve(t, s), Options{})
	_, err := c.Tools(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mcp list tools: the listing is over 4 MiB")

	small := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, &sdk.ServerOptions{PageSize: 2})
	for i := range 5 {
		sdk.AddTool(small, &sdk.Tool{Name: fmt.Sprintf("t%d", i), Description: long},
			func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
				return textResult("ok"), nil, nil
			})
	}
	c = dialTest(t, serve(t, small), Options{})
	tools, err := c.Tools(context.Background())
	require.NoError(t, err)
	assert.Len(t, tools, 5, "a listing in pages under the bound is whole")
}

// A failure that came with an HTTP answer carries the answer's status as a
// value: the SDK's error names it in words only.
func TestAFailedAnswersStatusIsAValue(t *testing.T) {
	var refuse atomic.Int32
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		code := int(refuse.Load())
		if code == 0 {
			return false
		}
		http.Error(w, "no: error 502 at 10.0.0.1", code)
		return true
	})
	refuse.Store(http.StatusUnauthorized)
	_, err := DialURL(context.Background(), srv.URL, opts(srv, Options{}))
	require.Error(t, err)
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusUnauthorized, se.Code)
	assert.Contains(t, err.Error(), "mcp connect: ", "the error reads as before")

	refuse.Store(0)
	c := dialTest(t, srv, Options{})
	_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.NoError(t, err)
	refuse.Store(http.StatusServiceUnavailable)
	_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.Error(t, err)
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusServiceUnavailable, se.Code)

	// A failure with no answer carries none, also right after one that had.
	refuse.Store(0)
	c2 := dialTest(t, srv, Options{Timeout: 200 * time.Millisecond})
	c2.timeout = 100 * time.Millisecond
	_, err = c2.Call(context.Background(), "slow", nil)
	require.Error(t, err)
	assert.False(t, errors.As(err, &se), "a call that timed out got no answer: %v", err)
}
