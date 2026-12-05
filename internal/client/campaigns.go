package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/xavidop/kojo/internal/store"
)

// NewCampaign is the body of POST /campaigns: a task and the repositories
// to run it in, by list, team and pattern together.
type NewCampaign struct {
	Title       string            `json:"title,omitempty"`
	Task        string            `json:"task"`
	Skill       string            `json:"skill,omitempty"`
	Inputs      map[string]string `json:"inputs,omitempty"`
	Repos       []string          `json:"repos,omitempty"`
	Team        string            `json:"team,omitempty"`
	Match       string            `json:"match,omitempty"`
	MaxParallel *int              `json:"max_parallel,omitempty"`
	Pilot       *int              `json:"pilot,omitempty"`
}

// CreateCampaign creates a pending campaign: nothing runs until it is
// confirmed with its cost bound.
func (c *Client) CreateCampaign(ctx context.Context, in NewCampaign) (*store.Campaign, error) {
	var out store.Campaign
	return &out, c.do(ctx, http.MethodPost, "/campaigns", in, &out)
}

// Campaigns lists campaigns, newest first, with their totals. An empty
// status lists all.
func (c *Client) Campaigns(ctx context.Context, status string, limit int) ([]store.CampaignView, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/campaigns"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out struct {
		Campaigns []store.CampaignView `json:"campaigns"`
	}
	return out.Campaigns, c.do(ctx, http.MethodGet, path, nil, &out)
}

// Campaign returns a campaign and where each of its repositories stands.
func (c *Client) Campaign(ctx context.Context, id string) (*store.CampaignView, error) {
	var out store.CampaignView
	return &out, c.do(ctx, http.MethodGet, "/campaigns/"+url.PathEscape(id), nil, &out)
}

// ConfirmCampaign starts a pending campaign. maxCostUSD is the bound the
// caller agreed to.
func (c *Client) ConfirmCampaign(ctx context.Context, id string, maxCostUSD float64) (*store.Campaign, error) {
	return c.campaignOp(ctx, id, "confirm", map[string]float64{"max_cost_usd": maxCostUSD})
}

// ContinueCampaign starts a paused campaign again; maxCostUSD raises its
// bound (0 keeps it).
func (c *Client) ContinueCampaign(ctx context.Context, id string, maxCostUSD float64) (*store.Campaign, error) {
	return c.campaignOp(ctx, id, "continue", map[string]float64{"max_cost_usd": maxCostUSD})
}

// CancelCampaign cancels a campaign and asks its open sessions to stop.
func (c *Client) CancelCampaign(ctx context.Context, id string) (*store.Campaign, error) {
	return c.campaignOp(ctx, id, "cancel", nil)
}

// RetryCampaign runs a campaign's failed repositories again.
func (c *Client) RetryCampaign(ctx context.Context, id string) (*store.Campaign, error) {
	return c.campaignOp(ctx, id, "retry", nil)
}

func (c *Client) campaignOp(ctx context.Context, id, op string, body any) (*store.Campaign, error) {
	var out store.Campaign
	return &out, c.do(ctx, http.MethodPost, "/campaigns/"+url.PathEscape(id)+"/"+op, body, &out)
}
