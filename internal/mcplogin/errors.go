package mcplogin

import (
	"errors"
	"fmt"

	"github.com/xavidop/kojo/internal/store"
)

// Kind is what an Error is about.
type Kind int

// The kinds of Error. KindOf gives 0 for an error that is not one.
const (
	// Refused is a use the configuration does not allow: a credential's
	// type for who names it, a host outside its hosts, a reference that
	// names no host.
	Refused Kind = iota + 1
	// NotConnected is a server whose login has no token kōjō can use.
	NotConnected
	// NoKey is a secret to seal or open while secrets.key is not set.
	NoKey
	// Upstream is a failure of a server kōjō asked: an authorization
	// server, a token endpoint, a cloud's identity service.
	Upstream
	// NotFound is a name kojo.yaml or the store does not hold. It is
	// store.ErrNotFound as well (errors.Is).
	NotFound
)

// Error is every error the package returns. Msg is fixed words, names
// from configuration, and two things a far end chose that the words need:
// a host an MCP server's challenge or an authorization server's metadata
// named (shownHost: printable ASCII, from an address of at most 512
// bytes) and an OAuth error code (answerCode: ^[a-z_]{1,40}$, holding
// none of the login's secrets). It is never a secret kōjō holds and never
// a server's own text, so a caller may show it as it is to whoever may
// see the login's state: an admin on Settings › MCP, an operator running
// doctor.
type Error struct {
	Kind Kind
	Msg  string
	// cause is what Unwrap gives, kept out of Msg.
	cause error
}

func (e *Error) Error() string { return e.Msg }

// Unwrap gives the error's cause; a NotFound error without one is
// store.ErrNotFound, so the dashboard answers it with 404.
func (e *Error) Unwrap() error {
	if e.cause == nil && e.Kind == NotFound {
		return store.ErrNotFound
	}
	return e.cause
}

// KindOf is the Kind of the Error err is or wraps, and 0 for any other
// error.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// refused is a Refused Error.
func refused(format string, a ...any) error {
	return &Error{Kind: Refused, Msg: fmt.Sprintf(format, a...)}
}

// notFound is a NotFound Error.
func notFound(format string, a ...any) error {
	return &Error{Kind: NotFound, Msg: fmt.Sprintf(format, a...), cause: store.ErrNotFound}
}
