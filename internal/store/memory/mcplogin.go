package memory

import (
	"bytes"
	"context"
	"sort"

	"github.com/xavidop/kojo/internal/store"
)

func loginKey(scope, server string) string { return scope + "\x00" + server }

// cloneLogin copies a login, its sealed parts included: clone goes through
// JSON, which leaves them out.
func cloneLogin(l *store.MCPLogin) *store.MCPLogin {
	c := clone(*l)
	c.Sealed, c.Pending = bytes.Clone(l.Sealed), bytes.Clone(l.Pending)
	return &c
}

// GetMCPLogin implements store.Store.
func (s *Store) GetMCPLogin(_ context.Context, scope, server string) (*store.MCPLogin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.logins[loginKey(scope, server)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return cloneLogin(l), nil
}

// ListMCPLogins implements store.Store.
func (s *Store) ListMCPLogins(_ context.Context, scope string) ([]store.MCPLogin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.MCPLogin
	for _, l := range s.logins {
		if scope == "" || l.Scope == scope {
			out = append(out, *cloneLogin(l))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		return out[i].Server < out[j].Server
	})
	return out, nil
}

// UpdateMCPLogin implements store.Store. Each login has a lock of its own,
// held for the whole of fn; mu is not, so fn holds up no other login and no
// other table.
func (s *Store) UpdateMCPLogin(ctx context.Context, scope, server string, fn func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	key := loginKey(scope, server)
	unlock, err := s.loginLocks.Lock(ctx, key)
	if err != nil {
		return nil, err
	}
	defer unlock()
	s.mu.Lock()
	l := &store.MCPLogin{Scope: scope, Server: server}
	if cur, ok := s.logins[key]; ok {
		l = cloneLogin(cur)
	}
	s.mu.Unlock()
	if err := fn(l); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l.Scope, l.Server, l.UpdatedAt = scope, server, s.now().UTC()
	s.logins[key] = cloneLogin(l)
	return l, nil
}

// DeleteMCPLogin implements store.Store. It takes the login's lock, so it
// waits for an update at work, as Postgres's row lock makes a delete wait.
func (s *Store) DeleteMCPLogin(ctx context.Context, scope, server string) (*store.MCPLogin, error) {
	key := loginKey(scope, server)
	unlock, err := s.loginLocks.Lock(ctx, key)
	if err != nil {
		return nil, err
	}
	defer unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.logins[key]
	if !ok {
		return nil, store.ErrNotFound
	}
	delete(s.logins, key)
	return l, nil
}
