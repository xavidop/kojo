package sentry

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/alerts"
)

// issue is what kōjō reads of an issue: "Retrieve an Issue",
// GET /api/0/organizations/{org}/issues/{issue_id}/.
type issue struct {
	ShortID   string     `json:"shortId"`
	Permalink string     `json:"permalink"`
	Status    string     `json:"status"`
	Count     flexString `json:"count"`
	UserCount int        `json:"userCount"`
	FirstSeen time.Time  `json:"firstSeen"`
	LastSeen  time.Time  `json:"lastSeen"`
}

// Enrich implements alerts.Source: the issue's short ID, page, status,
// event and user counts, and when it was first and last seen.
func (s *Source) Enrich(ctx context.Context, a *alerts.Alert) error {
	if !digitsOnly(a.IssueID) {
		return fmt.Errorf("sentry: issue ID %q is not a number", a.IssueID)
	}
	var is issue
	if err := s.get(ctx, "/api/0/organizations/"+url.PathEscape(s.cfg.Org)+"/issues/"+a.IssueID+"/", &is); err != nil {
		return err
	}
	if is.ShortID != "" {
		a.ShortID = is.ShortID
	}
	if webURL(is.Permalink) {
		a.URL = is.Permalink
	}
	a.Status = is.Status
	// Sentry writes the event count as a string.
	if n, err := strconv.Atoi(string(is.Count)); err == nil {
		a.Count = n
	}
	a.Users = is.UserCount
	a.FirstSeen, a.LastSeen = is.FirstSeen, is.LastSeen
	return nil
}

func digitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// webURL reports whether s is an http(s) address, the only kind kōjō links
// to.
func webURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}
