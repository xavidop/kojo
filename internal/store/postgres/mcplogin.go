package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xavidop/kojo/internal/store"
)

// mcpLoginColumns are the columns scanMCPLogin reads, in its order.
const mcpLoginColumns = `scope, server, status, key_id, body, sealed, pending, updated_at`

// scanMCPLogin reads a login. The columns win over what body holds; a NULL
// sealed part is nil.
func scanMCPLogin(row pgx.Row) (*store.MCPLogin, error) {
	var (
		l                            store.MCPLogin
		scope, server, status, keyID string
		body, sealed, pending        []byte
		updated                      time.Time
	)
	if err := row.Scan(&scope, &server, &status, &keyID, &body, &sealed, &pending, &updated); err != nil {
		return nil, notFound(err)
	}
	unjson(body, &l)
	l.Scope, l.Server, l.Status, l.KeyID = scope, server, status, keyID
	l.Sealed, l.Pending, l.UpdatedAt = sealed, pending, updated.UTC()
	return &l, nil
}

// GetMCPLogin implements store.Store.
func (s *Store) GetMCPLogin(ctx context.Context, scope, server string) (*store.MCPLogin, error) {
	return scanMCPLogin(s.pool.QueryRow(ctx, `SELECT `+mcpLoginColumns+` FROM mcp_logins
		WHERE scope = $1 AND server = $2`, scope, server))
}

// ListMCPLogins implements store.Store. COLLATE "C" orders byte by byte,
// as the memory store does, whatever the database's collation.
func (s *Store) ListMCPLogins(ctx context.Context, scope string) ([]store.MCPLogin, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+mcpLoginColumns+` FROM mcp_logins WHERE $1 = '' OR scope = $1
		ORDER BY scope COLLATE "C", server COLLATE "C"`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.MCPLogin
	for rows.Next() {
		l, err := scanMCPLogin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// UpdateMCPLogin implements store.Store. The login's row stays locked
// (SELECT … FOR UPDATE) from the read to the commit, so an update on another
// replica waits for this one and reads what it wrote: a refresh token, which
// a provider may accept only once, is sent by one replica at a time.
//
// fn may wait on an authorization server, so an update holds a connection
// for longer than most. An update of this process waits for another of the
// same login before it takes a connection (loginLocks); login updates take
// at most half of the holders' places at once (loginSlots, at least one),
// so leads and campaign updates keep the rest; and each takes one of those
// places before its connection (holders), so fn's own store calls get a
// connection in the end. fn must not update another login or a campaign.
func (s *Store) UpdateMCPLogin(ctx context.Context, scope, server string, fn func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	unlock, err := s.loginLocks.Lock(ctx, scope+"\x00"+server)
	if err != nil {
		return nil, err
	}
	defer unlock()
	select {
	case s.loginSlots <- struct{}{}:
		defer func() { <-s.loginSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	unhold, err := s.hold(ctx)
	if err != nil {
		return nil, err
	}
	defer unhold()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// Without a commit, the row this update created goes too.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	l, err := lockMCPLogin(ctx, tx, scope, server)
	if err != nil {
		return nil, err
	}
	if err := fn(l); err != nil {
		return nil, err
	}
	l.Scope, l.Server = scope, server
	body := *l
	body.UpdatedAt = time.Time{} // the column holds it
	// statement_timestamp, not now(): the transaction may have begun long
	// before, waiting for the row.
	if err := tx.QueryRow(ctx, `UPDATE mcp_logins SET status = $3, key_id = $4, body = $5, sealed = $6, pending = $7,
		updated_at = statement_timestamp() WHERE scope = $1 AND server = $2 RETURNING updated_at`,
		scope, server, l.Status, l.KeyID, jsonb(body), l.Sealed, l.Pending).Scan(&l.UpdatedAt); err != nil {
		return nil, err
	}
	l.UpdatedAt = l.UpdatedAt.UTC()
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return l, nil
}

// lockMCPLogin locks a login's row for tx, creating it when there is none;
// a login it created has only its scope and server. A row that another
// process deletes while tx waits for it is gone once tx gets the lock: the
// insert then runs again and creates it. Each such round needs another
// delete to commit in between, so three rounds that all lose return
// ErrConflict.
func lockMCPLogin(ctx context.Context, tx pgx.Tx, scope, server string) (*store.MCPLogin, error) {
	for range 3 {
		var created bool
		err := tx.QueryRow(ctx, `INSERT INTO mcp_logins (scope, server, status, body) VALUES ($1, $2, '', '{}')
			ON CONFLICT (scope, server) DO NOTHING RETURNING true`, scope, server).Scan(&created)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		l, err := scanMCPLogin(tx.QueryRow(ctx, `SELECT `+mcpLoginColumns+` FROM mcp_logins
			WHERE scope = $1 AND server = $2 FOR UPDATE`, scope, server))
		switch {
		case errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			return nil, err
		case created:
			return &store.MCPLogin{Scope: scope, Server: server}, nil
		}
		return l, nil
	}
	return nil, store.ErrConflict
}

// DeleteMCPLogin implements store.Store. The delete waits for the row lock
// of an update at work and removes what that update wrote.
func (s *Store) DeleteMCPLogin(ctx context.Context, scope, server string) (*store.MCPLogin, error) {
	return scanMCPLogin(s.pool.QueryRow(ctx, `DELETE FROM mcp_logins WHERE scope = $1 AND server = $2
		RETURNING `+mcpLoginColumns, scope, server))
}
