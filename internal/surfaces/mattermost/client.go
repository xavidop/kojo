package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	apiPrefix = "/api/v4"

	// maxResponse bounds what is read of one API response.
	maxResponse = 4 << 20
	// rateLimitRetries is how often a rate limited call (HTTP 429) is tried
	// again, and rateLimitWait the longest pause before each try.
	rateLimitRetries = 2
	rateLimitWait    = 5 * time.Second
)

// apiError is the body Mattermost answers a failed API call with.
type apiError struct {
	ID         string `json:"id"`
	Message    string `json:"message"`
	StatusCode int    `json:"status_code"`
}

func (e *apiError) Error() string {
	switch {
	case e.Message != "" && e.ID != "":
		return fmt.Sprintf("HTTP %d: %s (%s)", e.StatusCode, e.Message, e.ID)
	case e.Message != "":
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
	default:
		return fmt.Sprintf("HTTP %d", e.StatusCode)
	}
}

// refused reports whether err says the server does not accept the token:
// retrying the same call cannot succeed.
func refused(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.StatusCode == http.StatusUnauthorized
}

// user is the part of a Mattermost user the adapter reads. Email is empty
// when the server hides it from the bot.
type user struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	Email     string `json:"email"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Nickname  string `json:"nickname"`
	IsBot     bool   `json:"is_bot"`
}

// post is the part of a Mattermost post the adapter reads and writes.
type post struct {
	ID        string         `json:"id,omitempty"`
	UserID    string         `json:"user_id,omitempty"`
	ChannelID string         `json:"channel_id,omitempty"`
	RootID    string         `json:"root_id,omitempty"`
	Message   string         `json:"message"`
	Type      string         `json:"type,omitempty"`
	Props     map[string]any `json:"props,omitempty"`
}

// postPatch is the body of PUT /posts/{id}/patch. A nil field is left as it
// is; Props replaces all of the post's props.
type postPatch struct {
	Message *string        `json:"message,omitempty"`
	Props   map[string]any `json:"props,omitempty"`
}

// channel and team are the parts of those objects the adapter reads.
type channel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type team struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// call makes one API request with the bot's token. in is sent as JSON when
// it is not nil, and the answer is decoded into out when out is not nil. A
// rate limited call is tried again after the pause the server asks for.
func (a *Adapter) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return fmt.Errorf("encode the request: %w", err)
		}
	}
	for attempt := 0; ; attempt++ {
		wait, err := a.callOnce(ctx, method, path, body, out)
		if wait <= 0 || attempt >= rateLimitRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// callOnce makes the request once. retryIn is positive when the server
// rate limited the call and says when to try again.
func (a *Adapter) callOnce(ctx context.Context, method, path string, body []byte, out any) (retryIn time.Duration, err error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+apiPrefix+path, reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return 0, fmt.Errorf("read the response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &apiError{}
		// The body is Mattermost's error object, or a proxy's HTML page.
		_ = json.Unmarshal(data, apiErr)
		apiErr.StatusCode = resp.StatusCode
		if resp.StatusCode == http.StatusTooManyRequests {
			retryIn = rateLimitPause(resp.Header)
		}
		return retryIn, apiErr
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return 0, fmt.Errorf("decode the response: %w", err)
		}
	}
	return 0, nil
}

// rateLimitPause reads X-Ratelimit-Reset, the seconds until the limit
// resets, and bounds it.
func rateLimitPause(h http.Header) time.Duration {
	sec, err := strconv.Atoi(h.Get("X-Ratelimit-Reset"))
	if err != nil || sec < 1 {
		return time.Second
	}
	return min(time.Duration(sec)*time.Second, rateLimitWait)
}
