package main

import (
	"context"

	"github.com/xavidop/kojo/internal/store"
)

// demoSessionSecret signs the demo's report links. A real install sets
// server.auth.session_secret from a secret.
const demoSessionSecret = "dashdev-only-session-secret"

// markPublic records in a demo session's checkpoint that its repository was
// public when it ran, as the core does, so settings/reports' default
// (public_repos) lets an operator share its report.
func markPublic(ctx context.Context, st store.Store, ses *store.Session) error {
	ses.Checkpoint = raw(map[string]any{"clone_url": "https://github.com/acme/api.git", "base_branch": "main"})
	return st.UpdateSession(ctx, ses)
}
