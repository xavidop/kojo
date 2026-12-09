package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// KnowledgeFlags returns GET /knowledge/flags as it came. query holds the
// route's filters; empty values are left out.
func (c *Client) KnowledgeFlags(ctx context.Context, query url.Values) (json.RawMessage, error) {
	var b []byte
	return b, c.do(ctx, http.MethodGet, withQuery("/knowledge/flags", query), nil, &b)
}

// KnowledgeProposals returns GET /knowledge/proposals as it came.
func (c *Client) KnowledgeProposals(ctx context.Context, query url.Values) (json.RawMessage, error) {
	var b []byte
	return b, c.do(ctx, http.MethodGet, withQuery("/knowledge/proposals", query), nil, &b)
}

// KnowledgeProposal returns GET /knowledge/proposals/{id} as it came: the
// proposal with the memories and flags its operations name.
func (c *Client) KnowledgeProposal(ctx context.Context, id string) (json.RawMessage, error) {
	var b []byte
	return b, c.do(ctx, http.MethodGet, "/knowledge/proposals/"+url.PathEscape(id), nil, &b)
}

// StartCuration asks for a curator's pass over a scope (org or
// repo:<id>) and returns the answer as it came: the proposal and its
// session.
func (c *Client) StartCuration(ctx context.Context, scope string) (json.RawMessage, error) {
	var b []byte
	return b, c.do(ctx, http.MethodPost, "/knowledge/curate", map[string]string{"scope": scope}, &b)
}

func withQuery(path string, q url.Values) string {
	for k, v := range q {
		if len(v) == 0 || v[0] == "" {
			delete(q, k)
		}
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}
