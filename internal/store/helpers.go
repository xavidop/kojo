package store

import (
	"fmt"
	"strings"
)

// SessionTitle is the one-line title a session is listed under.
func SessionTitle(req Request) string {
	if req.Title != "" {
		if req.Number > 0 {
			return fmt.Sprintf("#%d %s", req.Number, req.Title)
		}
		return req.Title
	}
	t := strings.TrimSpace(req.Text)
	if i := strings.IndexByte(t, '\n'); i >= 0 {
		t = t[:i]
	}
	if r := []rune(t); len(r) > 100 {
		t = string(r[:99]) + "…"
	}
	if t == "" && req.Skill != "" {
		t = req.Skill
	}
	return t
}

// MatchAction reports whether an audit action matches a filter: an empty
// filter matches all, one ending in "." is a prefix, anything else is exact.
func MatchAction(filter, action string) bool {
	switch {
	case filter == "":
		return true
	case strings.HasSuffix(filter, "."):
		return strings.HasPrefix(action, filter)
	default:
		return filter == action
	}
}
