package client

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// ReportLink is a link to a session's shareable report.
type ReportLink struct {
	Session   string    `json:"session"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ShareReport makes a link to a session's report. A zero ttl takes the
// lifetime settings/reports sets.
func (c *Client) ShareReport(ctx context.Context, id string, ttl time.Duration) (*ReportLink, error) {
	body := map[string]any{}
	if ttl > 0 {
		body["ttl"] = ttl.String()
	}
	var l ReportLink
	return &l, c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/report", body, &l)
}

// RevokeReports ends every link to a session's report made so far.
func (c *Client) RevokeReports(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(id)+"/report", nil, nil)
}

// ReportHTML returns a session's report page, as a link would show it.
func (c *Client) ReportHTML(ctx context.Context, id string) ([]byte, error) {
	var b []byte
	return b, c.do(ctx, http.MethodGet, "/sessions/"+url.PathEscape(id)+"/report", nil, &b)
}
