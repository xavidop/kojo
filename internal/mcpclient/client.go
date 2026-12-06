// Package mcpclient is kōjō's client for remote MCP servers over Streamable
// HTTP. Every connection goes through an address guard (guard.go), so a
// server name cannot be used to reach the host's own network.
package mcpclient

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultTimeout   = 60 * time.Second
	defaultMaxResult = 65536
	truncationMarker = "\n[result truncated]"
)

// Tool is a tool a server offers.
type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	// ReadOnly and Destructive are the server's hints; nil when it gave none.
	ReadOnly, Destructive *bool
}

// Result is what a tool call returned.
type Result struct {
	Text      string
	IsError   bool
	Truncated bool
}

// Options configure a connection.
type Options struct {
	// Header and Value name one request header (such as Authorization) sent
	// with every request to the server. Value is a secret: never logged.
	Header, Value string
	// PrivateHosts name hosts (or *.domain patterns) allowed to resolve to
	// non-public addresses.
	PrivateHosts []string
	// Dev allows http:// and non-public addresses.
	Dev bool
	// Timeout bounds the connection and each call (default 60s).
	Timeout time.Duration
	// MaxResult bounds the text of a result in bytes (default 65536).
	MaxResult int

	// Test hooks.
	resolver  func(ctx context.Context, host string) ([]net.IP, error)
	dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	tlsConfig *tls.Config
}

// Client is a connection to one server.
type Client struct {
	session   *sdk.ClientSession
	transport *http.Transport
	timeout   time.Duration
	maxResult int

	mu    sync.Mutex
	tools []Tool
}

type headerTransport struct {
	next          http.RoundTripper
	header, value string
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h.header != "" {
		r = r.Clone(r.Context())
		r.Header.Set(h.header, h.value)
	}
	return h.next.RoundTrip(r)
}

func newTransport(o Options) *http.Transport {
	g := &guard{
		resolve:      o.resolver,
		dial:         o.dial,
		dev:          o.Dev,
		privateHosts: o.PrivateHosts,
		timeout:      10 * time.Second,
	}
	return &http.Transport{
		DialContext:         g.DialContext,
		TLSClientConfig:     o.tlsConfig,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		// A proxy from the environment would be dialed instead of the
		// server, and the guard would check the proxy only.
		Proxy: nil,
	}
}

// DialURL connects to the server at rawURL.
func DialURL(ctx context.Context, rawURL string, o Options) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("mcp url: %w", err)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && o.Dev:
	case u.Scheme == "http":
		return nil, errors.New("mcp url: http:// is refused outside dev mode, use https://")
	default:
		return nil, fmt.Errorf("mcp url: unsupported scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, errors.New("mcp url: no host")
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	if o.MaxResult <= 0 {
		o.MaxResult = defaultMaxResult
	}
	tr := newTransport(o)
	hc := &http.Client{Transport: headerTransport{next: tr, header: o.Header, value: o.Value}}
	c := sdk.NewClient(&sdk.Implementation{Name: "kojo", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	cs, err := c.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: rawURL, HTTPClient: hc, MaxRetries: -1,
		// Nothing here needs server-initiated messages, and with retries
		// off the session would end for good when that stream does.
		DisableStandaloneSSE: true}, nil)
	if err != nil {
		tr.CloseIdleConnections()
		return nil, fmt.Errorf("mcp connect: %w", err)
	}
	return &Client{session: cs, transport: tr, timeout: o.Timeout, maxResult: o.MaxResult}, nil
}

// Tools lists the server's tools. The list is cached after the first call.
func (c *Client) Tools(ctx context.Context) ([]Tool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tools != nil {
		return append([]Tool(nil), c.tools...), nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	out := []Tool{}
	cursor := ""
	for page := 0; page < 100; page++ {
		res, err := c.session.ListTools(ctx, &sdk.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("mcp list tools: %w", err)
		}
		for _, t := range res.Tools {
			schema, err := json.Marshal(t.InputSchema)
			if err != nil {
				return nil, fmt.Errorf("mcp tool %s: schema: %w", t.Name, err)
			}
			tool := Tool{Name: t.Name, Description: t.Description, InputSchema: schema}
			if a := t.Annotations; a != nil {
				ro := a.ReadOnlyHint
				tool.ReadOnly = &ro
				tool.Destructive = a.DestructiveHint
			}
			out = append(out, tool)
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	c.tools = out
	return append([]Tool(nil), out...), nil
}

// Call runs a tool. args is a JSON object (or empty). A tool that failed is
// a Result with IsError, not an error.
func (c *Client) Call(ctx context.Context, tool string, args json.RawMessage) (Result, error) {
	var a any
	if len(args) > 0 {
		var m map[string]any
		if err := json.Unmarshal(args, &m); err != nil {
			return Result{}, fmt.Errorf("mcp call %s: arguments: %w", tool, err)
		}
		a = m
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res, err := c.session.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: a})
	if err != nil {
		return Result{}, fmt.Errorf("mcp call %s: %w", tool, err)
	}
	var parts []string
	for _, ct := range res.Content {
		switch v := ct.(type) {
		case *sdk.TextContent:
			parts = append(parts, v.Text)
		case *sdk.ImageContent:
			parts = append(parts, "[image content omitted]")
		case *sdk.AudioContent:
			parts = append(parts, "[audio content omitted]")
		case *sdk.ResourceLink:
			parts = append(parts, "[resource_link content omitted]")
		case *sdk.EmbeddedResource:
			parts = append(parts, "[resource content omitted]")
		default:
			parts = append(parts, "[unknown content omitted]")
		}
	}
	out := Result{Text: strings.Join(parts, "\n"), IsError: res.IsError}
	if len(out.Text) > c.maxResult {
		cut := c.maxResult - len(truncationMarker)
		if cut < 0 {
			cut = 0
		}
		for cut > 0 && !utf8.RuneStart(out.Text[cut]) {
			cut--
		}
		out.Text = out.Text[:cut] + truncationMarker
		if len(out.Text) > c.maxResult {
			out.Text = out.Text[:c.maxResult]
		}
		out.Truncated = true
	}
	return out, nil
}

// Close ends the session and closes its idle connections.
func (c *Client) Close() error {
	err := c.session.Close()
	c.transport.CloseIdleConnections()
	return err
}
