package teams

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// keysMaxAge is how old the cached signing keys may get before a
	// request fetches them again. Microsoft asks for a refresh at least
	// once every 24 hours.
	keysMaxAge = 24 * time.Hour
	// keysRefreshEvery is how often Run refreshes them in the background.
	keysRefreshEvery = 6 * time.Hour
	// keysRetryGap is the least time between two fetches that a request
	// triggers: after a failed fetch, and for a token whose key is not in
	// the cache. It bounds what a flood of forged tokens can cause.
	keysRetryGap = time.Minute
	// clockSkew is the tolerance on a token's validity period.
	clockSkew = 5 * time.Minute
	// minKeyBits is the smallest RSA key a token may be signed with.
	minKeyBits = 2048
	// maxKeysBody bounds the metadata and key documents.
	maxKeysBody = 1 << 20
)

var (
	// errKeysUnavailable means the signing keys could not be fetched, so
	// no token can be checked. The request is answered with 503, not 401.
	errKeysUnavailable = errors.New("the Bot Connector's signing keys are not available")
	errNoToken         = errors.New("the Authorization header carries no bearer token")
	errUnknownKey      = errors.New("the token is signed with a key the Bot Connector does not publish")
	errWrongAudience   = errors.New("the token was not issued for this bot (audience)")
	errNoServiceURL    = errors.New("the token has no serviceurl claim, or two that disagree")
)

// signingAlgs are the algorithms a token may be signed with. The OpenID
// metadata narrows the list; anything that is not RSA is never accepted.
var signingAlgs = []string{"RS256", "RS384", "RS512"}

// signingKey is one key of the Bot Connector's key set.
type signingKey struct {
	public *rsa.PublicKey
	// endorsements are the channels the key vouches for: an activity of
	// channel msteams must come with a token signed by a key that lists it.
	endorsements []string
}

// keyCache is the Bot Connector's OpenID metadata and key set.
type keyCache struct {
	mu      sync.Mutex
	keys    map[string]signingKey // by key ID
	issuer  string
	algs    []string
	fetched time.Time // last successful fetch
	tried   time.Time // last attempt
}

// caller is what a verified token says about a request.
type caller struct {
	// serviceURL is the token's serviceurl claim: the Bot Connector
	// endpoint the activity must name.
	serviceURL string
	// endorsements are those of the key that signed the token.
	endorsements []string
}

// authenticate verifies the bearer token of an incoming request: signature
// against the published keys, issuer, audience, validity period. It returns
// what the token vouches for; the caller compares that with the activity.
func (a *Adapter) authenticate(ctx context.Context, authorization string) (caller, error) {
	scheme, raw, ok := strings.Cut(strings.TrimSpace(authorization), " ")
	raw = strings.TrimSpace(raw)
	if !ok || !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return caller{}, errNoToken
	}
	issuer, algs, err := a.keySettings(ctx)
	if err != nil {
		return caller{}, err
	}

	var used signingKey
	claims := jwt.MapClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods(algs),
		jwt.WithIssuer(issuer),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(clockSkew),
		jwt.WithTimeFunc(a.clock),
	)
	_, err = parser.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		key, err := a.keyByID(ctx, kid)
		if err != nil {
			return nil, err
		}
		used = key
		return key.public, nil
	})
	if err != nil {
		return caller{}, err
	}

	// The audience is the bot's app ID: a GUID, compared without case.
	audience, err := claims.GetAudience()
	if err != nil || len(audience) == 0 {
		return caller{}, errWrongAudience
	}
	for _, aud := range audience {
		if !strings.EqualFold(aud, a.appID) {
			return caller{}, errWrongAudience
		}
	}

	// The claim is spelled "serviceurl" in tokens and "serviceUrl" in
	// Microsoft's description of them.
	var serviceURL string
	for name, v := range claims {
		if !strings.EqualFold(name, "serviceurl") {
			continue
		}
		s, _ := v.(string)
		if s == "" || (serviceURL != "" && !sameURL(s, serviceURL)) {
			return caller{}, errNoServiceURL
		}
		serviceURL = s
	}
	if serviceURL == "" {
		return caller{}, errNoServiceURL
	}
	return caller{serviceURL: serviceURL, endorsements: used.endorsements}, nil
}

// sameURL compares two service URLs, ignoring a trailing slash.
func sameURL(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// keySettings returns the issuer and the algorithms tokens must have,
// fetching the key set first when none is cached or the cached one is old.
// Old keys keep being used while a refresh fails.
func (a *Adapter) keySettings(ctx context.Context) (issuer string, algs []string, err error) {
	a.keys.mu.Lock()
	defer a.keys.mu.Unlock()
	now := a.now()
	stale := a.keys.keys == nil || now.Sub(a.keys.fetched) > keysMaxAge
	if stale && (a.keys.tried.IsZero() || now.Sub(a.keys.tried) >= keysRetryGap) {
		if err := a.fetchKeys(ctx); err != nil {
			a.log.Warn("teams: could not fetch the Bot Connector's signing keys", "error", err)
		}
	}
	if a.keys.keys == nil {
		return "", nil, errKeysUnavailable
	}
	return a.keys.issuer, a.keys.algs, nil
}

// keyByID returns the key a token names. A key ID that is not cached may be
// a new key, so the key set is fetched again, at most once per keysRetryGap.
func (a *Adapter) keyByID(ctx context.Context, kid string) (signingKey, error) {
	if kid == "" {
		return signingKey{}, errUnknownKey
	}
	a.keys.mu.Lock()
	defer a.keys.mu.Unlock()
	if k, ok := a.keys.keys[kid]; ok {
		return k, nil
	}
	if a.now().Sub(a.keys.tried) < keysRetryGap {
		return signingKey{}, errUnknownKey
	}
	if err := a.fetchKeys(ctx); err != nil {
		a.log.Warn("teams: could not fetch the Bot Connector's signing keys", "error", err)
		return signingKey{}, errUnknownKey
	}
	if k, ok := a.keys.keys[kid]; ok {
		return k, nil
	}
	return signingKey{}, errUnknownKey
}

// refreshKeys fetches the OpenID metadata and the key set now.
func (a *Adapter) refreshKeys(ctx context.Context) error {
	a.keys.mu.Lock()
	defer a.keys.mu.Unlock()
	return a.fetchKeys(ctx)
}

// fetchKeys replaces the cached key set. The caller holds the cache's lock.
func (a *Adapter) fetchKeys(ctx context.Context) error {
	a.keys.tried = a.now()

	var meta struct {
		Issuer  string   `json:"issuer"`
		JWKSURI string   `json:"jwks_uri"`
		Algs    []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := a.getJSON(ctx, a.metadataURL, &meta); err != nil {
		return fmt.Errorf("OpenID metadata: %w", err)
	}
	jwks, err := url.Parse(meta.JWKSURI)
	if err != nil || jwks.Host == "" {
		return fmt.Errorf("OpenID metadata: jwks_uri %q is not a URL", meta.JWKSURI)
	}
	if strings.HasPrefix(a.metadataURL, "https://") && jwks.Scheme != "https" {
		return fmt.Errorf("OpenID metadata: jwks_uri %q is not https", meta.JWKSURI)
	}

	var set struct {
		Keys []struct {
			Kty          string   `json:"kty"`
			Use          string   `json:"use"`
			Kid          string   `json:"kid"`
			N            string   `json:"n"`
			E            string   `json:"e"`
			Endorsements []string `json:"endorsements"`
		} `json:"keys"`
	}
	if err := a.getJSON(ctx, jwks.String(), &set); err != nil {
		return fmt.Errorf("signing keys: %w", err)
	}
	keys := make(map[string]signingKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Kid == "" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		pub, err := rsaKey(k.N, k.E)
		if err != nil {
			a.log.Debug("teams: signing key skipped", "kid", k.Kid, "reason", err.Error())
			continue
		}
		keys[k.Kid] = signingKey{public: pub, endorsements: k.Endorsements}
	}
	if len(keys) == 0 {
		return errors.New("signing keys: the document holds no usable RSA key")
	}

	var algs []string
	for _, alg := range signingAlgs {
		for _, offered := range meta.Algs {
			if offered == alg {
				algs = append(algs, alg)
			}
		}
	}
	if len(meta.Algs) == 0 {
		algs = []string{"RS256"}
	}
	if len(algs) == 0 {
		return fmt.Errorf("OpenID metadata: no RSA signing algorithm among %v", meta.Algs)
	}
	issuer := meta.Issuer
	if issuer == "" {
		issuer = defaultIssuer
	}

	a.keys.keys, a.keys.issuer, a.keys.algs, a.keys.fetched = keys, issuer, algs, a.now()
	return nil
}

// rsaKey builds a public key from the base64url modulus and exponent of a
// JSON Web Key.
func rsaKey(n, e string) (*rsa.PublicKey, error) {
	nb, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(n, "="))
	if err != nil || len(nb) == 0 {
		return nil, errors.New("the modulus is not base64url")
	}
	eb, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(e, "="))
	if err != nil || len(eb) == 0 || len(eb) > 4 {
		return nil, errors.New("the exponent is not base64url")
	}
	exp := 0
	for _, b := range eb {
		exp = exp<<8 | int(b)
	}
	mod := new(big.Int).SetBytes(nb)
	if mod.BitLen() < minKeyBits {
		return nil, fmt.Errorf("the key has %d bits, fewer than %d", mod.BitLen(), minKeyBits)
	}
	if exp < 3 || exp%2 == 0 {
		return nil, errors.New("the exponent is not valid")
	}
	return &rsa.PublicKey{N: mod, E: exp}, nil
}

// getJSON fetches a JSON document.
func (a *Adapter) getJSON(ctx context.Context, target string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeysBody))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", target, resp.Status)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("GET %s: the answer is not JSON", target)
	}
	return nil
}
