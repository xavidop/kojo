package github

import (
	"crypto/rsa"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Name is the forge name of this adapter.
const Name = "github"

const (
	defaultAPI = "https://api.github.com"
	userAgent  = "kojo"
	// defaultTimeout bounds one request of the default HTTP client.
	defaultTimeout = 30 * time.Second
)

var _ forge.Forge = (*Forge)(nil)

// Forge is a GitHub App on github.com or on a GitHub Enterprise instance.
// It is safe for concurrent use.
type Forge struct {
	appID  string
	key    *rsa.PrivateKey
	secret []byte

	api     string // API root, no trailing slash
	graphql string // GraphQL endpoint
	web     string // web root, no trailing slash
	apiHost string
	gitHost string

	http *http.Client
	log  *slog.Logger
	now  func() time.Time

	mu       sync.Mutex
	slug     string
	repoInst map[string]int64       // lower-cased owner/name → installation
	tokens   map[int64]*cachedToken // installation → token
}

// options are the settings shared by New and ExchangeManifestCode.
type options struct {
	http *http.Client
	log  *slog.Logger
	now  func() time.Time
	slug string
}

// Option configures New and ExchangeManifestCode.
type Option func(*options)

// WithHTTPClient sets the HTTP client. The default has a 30 second timeout.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) {
		if c != nil {
			o.http = c
		}
	}
}

// WithLogger sets the logger. The default is slog.Default.
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.log = l
		}
	}
}

// WithClock sets the clock used for JWTs and token expiry. The default is
// time.Now.
func WithClock(now func() time.Time) Option {
	return func(o *options) {
		if now != nil {
			o.now = now
		}
	}
}

// WithAppSlug sets the App's slug (the "kojo" of "kojo[bot]"), which saves
// the request that looks it up. The setup command knows it from the
// manifest exchange.
func WithAppSlug(slug string) Option {
	return func(o *options) { o.slug = slug }
}

func newOptions(opts []Option) options {
	o := options{http: &http.Client{Timeout: defaultTimeout}, log: slog.Default(), now: time.Now}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// New builds the adapter from the deployment config. It reads and parses
// the App's private key but makes no request.
func New(cfg config.GitHub, opts ...Option) (*Forge, error) {
	if strings.TrimSpace(cfg.AppID) == "" {
		return nil, fmt.Errorf("github: app_id is required")
	}
	key, err := loadKey(cfg)
	if err != nil {
		return nil, err
	}
	ep, err := resolveEndpoints(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	o := newOptions(opts)
	return &Forge{
		appID:    strings.TrimSpace(cfg.AppID),
		key:      key,
		secret:   []byte(cfg.WebhookSecret),
		api:      ep.api,
		graphql:  ep.graphql,
		web:      ep.web,
		apiHost:  ep.apiHost,
		gitHost:  ep.gitHost,
		http:     o.http,
		log:      o.log,
		now:      o.now,
		slug:     o.slug,
		repoInst: map[string]int64{},
		tokens:   map[int64]*cachedToken{},
	}, nil
}

// Name is "github".
func (f *Forge) Name() string { return Name }

func loadKey(cfg config.GitHub) (*rsa.PrivateKey, error) {
	pem := cfg.PrivateKey
	switch {
	case pem != "":
		// A key passed through an environment variable often has its
		// newlines escaped.
		if !strings.Contains(pem, "\n") {
			pem = strings.ReplaceAll(pem, `\n`, "\n")
		}
	case cfg.PrivateKeyFile != "":
		b, err := os.ReadFile(cfg.PrivateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("github: reading private_key_file: %w", err)
		}
		pem = string(b)
	default:
		return nil, fmt.Errorf("github: private_key or private_key_file is required")
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(pem))
	if err != nil {
		return nil, fmt.Errorf("github: the App private key is not an RSA key in PEM: %w", err)
	}
	return key, nil
}

// endpoints are the URLs and hosts of one GitHub instance.
type endpoints struct {
	api, graphql, web string
	apiHost, gitHost  string
}

// resolveEndpoints derives every endpoint from the configured API root.
//
//	""                              github.com
//	https://api.acme.ghe.com        Enterprise Cloud: git on acme.ghe.com
//	https://ghe.example.com/api/v3  Enterprise Server: git on the same host
func resolveEndpoints(baseURL string) (endpoints, error) {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultAPI
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return endpoints{}, fmt.Errorf("github: base_url %q is not an http(s) URL", baseURL)
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	// The hosts are allowlist entries: with the port when it is not 443 or
	// 80, so the proxy sets the credentials on that port.
	ep := endpoints{api: u.String(), apiHost: sandbox.EgressHost(u), gitHost: sandbox.EgressHost(u)}
	webHost := u.Host
	if u.Path == "" && strings.HasPrefix(webHost, "api.") {
		webHost = strings.TrimPrefix(webHost, "api.")
		ep.gitHost = strings.TrimPrefix(ep.gitHost, "api.")
	}
	ep.web = u.Scheme + "://" + webHost
	if root, ok := strings.CutSuffix(ep.api, "/api/v3"); ok {
		ep.graphql = root + "/api/graphql"
	} else {
		ep.graphql = ep.api + "/graphql"
	}
	return ep, nil
}
