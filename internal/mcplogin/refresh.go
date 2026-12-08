package mcplogin

import (
	"context"

	"github.com/xavidop/kojo/internal/config"
)

// storedLogin is the login an admin stored for the url server called name
// in scope through its oauth block. Until stored logins are read, every
// such server is not connected.
func (r *Resolver) storedLogin(ctx context.Context, scope, name string, srv config.MCPServer) (*Login, error) {
	return nil, &Error{Kind: NotConnected, Msg: notConnected}
}
