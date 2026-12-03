package teams

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// tokenSkew is how long before its expiry a cached token stops being
	// used, so that no call is made with a token about to expire.
	tokenSkew = 5 * time.Minute
	// tokenMinLife is the validity assumed for a token whose response gives
	// none.
	tokenMinLife = time.Minute
	// maxTokenBody bounds the token endpoint's answer.
	maxTokenBody = 1 << 16
)

// tokenCache holds the bot's access token for the Bot Connector. The value
// is never logged and never leaves the process except in the Authorization
// header of a call to a trusted service URL.
type tokenCache struct {
	mu      sync.Mutex
	value   string
	expires time.Time
}

// token returns the access token, getting a new one when none is cached or
// the cached one is within tokenSkew of its expiry. Concurrent callers wait
// for one request.
func (a *Adapter) token(ctx context.Context) (string, error) {
	a.tokens.mu.Lock()
	defer a.tokens.mu.Unlock()
	if a.tokens.value != "" && a.now().Before(a.tokens.expires.Add(-tokenSkew)) {
		return a.tokens.value, nil
	}
	return a.fetchToken(ctx)
}

// freshToken gets a new token whatever is cached. Check uses it, so that a
// password changed since the last token is noticed.
func (a *Adapter) freshToken(ctx context.Context) (string, error) {
	a.tokens.mu.Lock()
	defer a.tokens.mu.Unlock()
	return a.fetchToken(ctx)
}

// dropToken forgets the cached token when it is still the one the Bot
// Connector refused.
func (a *Adapter) dropToken(refused string) {
	a.tokens.mu.Lock()
	defer a.tokens.mu.Unlock()
	if a.tokens.value == refused {
		a.tokens.value, a.tokens.expires = "", time.Time{}
	}
}

// seconds reads expires_in, which Entra ID sends as a number and older
// endpoints as a string.
type seconds int64

func (s *seconds) UnmarshalJSON(b []byte) error {
	n, err := strconv.ParseInt(strings.Trim(string(b), `"`), 10, 64)
	if err != nil {
		return fmt.Errorf("expires_in %s is not a number of seconds", string(b))
	}
	*s = seconds(n)
	return nil
}

// fetchToken asks Entra ID for a token with the client credentials flow and
// caches it. The caller holds the cache's lock.
func (a *Adapter) fetchToken(ctx context.Context) (string, error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {a.appID},
		"client_secret": {a.cfg.AppPassword},
		"scope":         {a.scope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("teams: get an access token: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("teams: get an access token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody))
	if err != nil {
		return "", fmt.Errorf("teams: get an access token: %w", err)
	}

	var out struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   seconds `json:"expires_in"`
		Error       string  `json:"error"`
		Description string  `json:"error_description"`
	}
	decodeErr := json.Unmarshal(body, &out)
	if resp.StatusCode != http.StatusOK || out.Error != "" {
		// Entra ID explains itself: invalid_client with AADSTS7000215 is
		// a wrong password, AADSTS700016 an app ID unknown to the tenant.
		reason := resp.Status
		if out.Error != "" {
			reason = out.Error
			if d := firstLine(out.Description); d != "" {
				reason += ": " + d
			}
		}
		return "", fmt.Errorf("teams: get an access token for app %s: %s", a.appID, reason)
	}
	if decodeErr != nil || out.AccessToken == "" {
		return "", fmt.Errorf("teams: get an access token for app %s: the answer holds no access_token", a.appID)
	}

	life := time.Duration(out.ExpiresIn) * time.Second
	if life < tokenMinLife {
		life = tokenMinLife
	}
	a.tokens.value, a.tokens.expires = out.AccessToken, a.now().Add(life)
	return out.AccessToken, nil
}

// firstLine is the first line of s, shortened. Entra ID's error descriptions
// go on with trace and correlation IDs.
func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return truncate(strings.TrimSpace(s), 300)
}
