package mcplogin

import (
	"context"

	"github.com/xavidop/kojo/internal/config"
)

// clientCredentials is the login of the url server called name whose oauth
// block names a client and no person: a token from the client credentials
// grant. Until that grant is made, every such server is not connected.
func (r *Resolver) clientCredentials(ctx context.Context, name string, srv config.MCPServer) (*Login, error) {
	return nil, &Error{Kind: NotConnected, Msg: notConnected}
}
