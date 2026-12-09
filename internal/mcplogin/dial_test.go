package mcplogin

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
)

// dials is a Deps.Dial that records every address it is asked to open. It
// opens those on loopback and refuses every other, so no test of it
// connects off the machine.
type dials struct {
	mu    sync.Mutex
	addrs []string
}

func (d *dials) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.addrs = append(d.addrs, addr)
	d.mu.Unlock()
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("the test opens no connection to %s", addr)
	}
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
}

func (d *dials) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.addrs)
}

// TestTheFlowsDialUnderTheGuard: Deps.Dial opens a sign-in's sockets, and
// is asked for an address only once kōjō's checks let it through:
// checkEndpoint's for an address written as an IP or over plain http, and
// the address guard's for a host name that resolves to an address it
// refuses (localhost, which mcp.private_hosts does not list here).
func TestTheFlowsDialUnderTheGuard(t *testing.T) {
	s := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	port := u.Port()

	for name, tc := range map[string]struct {
		url   string
		words []string
	}{
		"a private network":               {url: "https://10.0.0.5/mcp", words: []string{"10.0.0.5", "not public"}},
		"the cloud metadata service":      {url: "https://169.254.169.254/mcp", words: []string{"169.254.169.254", "not public"}},
		"the IPv6 cloud metadata address": {url: "https://[fd00:ec2::254]/mcp", words: []string{"fd00:ec2::254", "not public"}},
		"plain http outside dev mode":     {url: "http://127.0.0.1:" + port + "/mcp", words: []string{"plain http"}},
		// checkEndpoint does not look up names: the guard refuses this one.
		"a name the guard refuses": {url: "https://localhost:" + port + "/mcp", words: []string{"not public", "mcp.private_hosts"}},
	} {
		t.Run(name, func(t *testing.T) {
			d := &dials{}
			r, _ := tlsResolver(s, Deps{Dial: d.dial})
			before := len(s.Seen())
			_, err := r.discover(context.Background(), "tracker", oauthEntry(tc.url, config.MCPOAuth{}))
			require.Error(t, err)
			assert.Equal(t, Refused, KindOf(err), "%v", err)
			for _, w := range tc.words {
				assert.Contains(t, Message(err), w)
			}
			assert.Empty(t, d.seen(), "the dial was not asked")
			assert.Len(t, s.Seen(), before, "nothing reached the server")
		})
	}

	// The positive control: an address the checks let through (127.0.0.1,
	// which tlsResolver lists) is opened by the dial, and the whole
	// discovery goes over it.
	d := &dials{}
	r, _ := tlsResolver(s, Deps{Dial: d.dial})
	_, err = r.discover(context.Background(), "tracker", oauthEntry(s.URL, config.MCPOAuth{}))
	require.NoError(t, err)
	require.NotEmpty(t, d.seen())
	for _, a := range d.seen() {
		h, _, err := net.SplitHostPort(a)
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1", h)
	}
	assert.NotEmpty(t, s.Seen(), "the server was asked through the dial")
}

// TestNothingInProductionSetsADial: the dials a test puts under the
// address guard (Deps.Dial, mcpclient.Options.Dial, core.Engine.MCPDial)
// are set by no file a production build is made of, but for the one
// setting that hands Deps.Dial on to the flow clients' options. Each
// non-test file of internal and cmd is parsed: a field named Dial or
// MCPDial on the left of an assignment (alone or among several, in any
// position, with any operator) or as the key of a composite literal is a
// setting. The parse has no types, so a Dial field of another type counts
// too: production sets none today.
func TestNothingInProductionSetsADial(t *testing.T) {
	fields := map[string]bool{"Dial": true, "MCPDial": true}
	// The settings allowed, by file, as written, with how many of each:
	// the found ones must be exactly these, so the one in httpx.go is the
	// positive control.
	allowed := map[string]map[string]int{"internal/mcplogin/httpx.go": {"Dial: r.d.Dial": 1}}
	root := filepath.Join("..", "..")
	found := map[string]map[string]int{}
	fset := token.NewFileSet()
	for _, dir := range []string{"internal", "cmd"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel := filepath.ToSlash(strings.TrimPrefix(p, root+string(filepath.Separator)))
			note := func(setting string) {
				if found[rel] == nil {
					found[rel] = map[string]int{}
				}
				found[rel][setting]++
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for _, l := range n.Lhs {
						if s, ok := ast.Unparen(l).(*ast.SelectorExpr); ok && fields[s.Sel.Name] {
							note(types.ExprString(s) + " " + n.Tok.String())
						}
					}
				case *ast.KeyValueExpr:
					if k, ok := n.Key.(*ast.Ident); ok && fields[k.Name] {
						note(k.Name + ": " + types.ExprString(n.Value))
					}
				}
				return true
			})
			return nil
		}))
	}
	assert.Equal(t, allowed, found, "the settings of a dial in production files")
}
