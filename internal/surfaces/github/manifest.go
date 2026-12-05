package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// WebhookPath is where the core receives GitHub deliveries, below the
// public URL.
const WebhookPath = "/webhooks/github"

// permission is one repository permission the App needs.
type permission struct {
	name, level string
}

// requiredPermissions is the least kōjō can work with. The manifest asks
// for exactly these and Check verifies them.
var requiredPermissions = []permission{
	{"metadata", "read"},       // repositories, collaborators, rulesets
	{"contents", "write"},      // read files, commit to kojo/* branches and to the branch of a pull request whose author asked
	{"issues", "write"},        // read issues, comment
	{"pull_requests", "write"}, // list, read, open, edit, comment on and merge pull requests
	{"checks", "read"},         // check runs of a commit
	{"statuses", "read"},       // commit statuses of a commit
	{"administration", "read"}, // classic branch protection
}

// ManifestOptions are the parts of an App manifest that do not follow from
// the public URL.
type ManifestOptions struct {
	// Name is the App's name, which also becomes its slug and the login
	// people mention. App names are unique on a GitHub instance. Default
	// "kojo".
	Name string
	// RedirectURL is where GitHub sends the browser, with ?code=..., once
	// the App is created. The setup command listens there.
	RedirectURL string
	// Public lets other accounts install the App. Default false: only the
	// owner can.
	Public bool
}

// Manifest returns the GitHub App manifest, as JSON, for a kōjō reachable
// at publicURL. The setup command posts it to ManifestFormURL in a form
// field named "manifest"; GitHub answers with a code for
// ExchangeManifestCode.
//
// The App receives webhooks at publicURL + WebhookPath, has the minimal
// permissions (contents and pull requests and issues: write; checks,
// statuses, metadata and administration: read) and subscribes to the events
// ParseWebhook handles.
func Manifest(publicURL string, opts ManifestOptions) ([]byte, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(publicURL), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("github: public URL %q is not an http(s) URL", publicURL)
	}
	public := u.String()
	name := opts.Name
	if name == "" {
		name = "kojo"
	}
	type hook struct {
		URL    string `json:"url"`
		Active bool   `json:"active"`
	}
	manifest := struct {
		Name               string            `json:"name"`
		URL                string            `json:"url"`
		Description        string            `json:"description"`
		HookAttributes     hook              `json:"hook_attributes"`
		RedirectURL        string            `json:"redirect_url,omitempty"`
		Public             bool              `json:"public"`
		DefaultPermissions map[string]string `json:"default_permissions"`
		DefaultEvents      []string          `json:"default_events"`
	}{
		Name:               name,
		URL:                public,
		Description:        "kōjō software factory: turns issues and mentions into draft pull requests.",
		HookAttributes:     hook{URL: public + WebhookPath, Active: true},
		RedirectURL:        opts.RedirectURL,
		Public:             opts.Public,
		DefaultPermissions: map[string]string{},
		DefaultEvents:      slices.Clone(handledEvents),
	}
	for _, p := range requiredPermissions {
		manifest.DefaultPermissions[p.name] = p.level
	}
	return json.MarshalIndent(manifest, "", "  ")
}

// ManifestFormURL is the page the manifest is posted to: the App settings
// of the signed-in user, or of org when org is set. baseURL is
// config.GitHub.BaseURL (empty for github.com). state comes back with the
// code, to tie the redirect to the request.
func ManifestFormURL(baseURL, org, state string) (string, error) {
	ep, err := resolveEndpoints(baseURL)
	if err != nil {
		return "", err
	}
	target := ep.web + "/settings/apps/new"
	if org != "" {
		target = ep.web + "/organizations/" + url.PathEscape(org) + "/settings/apps/new"
	}
	if state != "" {
		target += "?" + url.Values{"state": {state}}.Encode()
	}
	return target, nil
}

// AppCredentials is what GitHub returns once for a new App. Everything but
// the ID, slug and URLs is a secret.
type AppCredentials struct {
	// AppID goes into config.GitHub.AppID.
	AppID string
	// Slug is the App's URL name; its bot account is "<slug>[bot]".
	Slug string
	Name string
	// Owner is the user or organization that owns the App.
	Owner string
	// HTMLURL is the App's public page, where it is installed from.
	HTMLURL string
	// PrivateKey is the PEM private key (config.GitHub.PrivateKey).
	PrivateKey string
	// WebhookSecret goes into config.GitHub.WebhookSecret.
	WebhookSecret string
	// ClientID and ClientSecret are the App's OAuth credentials. kōjō does
	// not use them.
	ClientID     string
	ClientSecret string
}

// ExchangeManifestCode trades the temporary code of the manifest flow for
// the new App's credentials. The code is valid for one hour and one use.
// baseURL is config.GitHub.BaseURL (empty for github.com). Of the options,
// WithHTTPClient and WithLogger apply.
func ExchangeManifestCode(ctx context.Context, baseURL, code string, opts ...Option) (*AppCredentials, error) {
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("github: the manifest code is empty")
	}
	ep, err := resolveEndpoints(baseURL)
	if err != nil {
		return nil, err
	}
	o := newOptions(opts)
	f := &Forge{api: ep.api, http: o.http, log: o.log, now: o.now}

	var out struct {
		ID            int64  `json:"id"`
		Slug          string `json:"slug"`
		Name          string `json:"name"`
		HTMLURL       string `json:"html_url"`
		PEM           string `json:"pem"`
		WebhookSecret string `json:"webhook_secret"`
		ClientID      string `json:"client_id"`
		ClientSecret  string `json:"client_secret"`
		Owner         struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	rq := request{method: http.MethodPost, path: "/app-manifests/" + url.PathEscape(code) + "/conversions"}
	if err := f.call(ctx, rq, &out); err != nil {
		return nil, err
	}
	if out.ID == 0 || out.PEM == "" {
		return nil, errors.New("github: the manifest conversion returned no App ID or private key")
	}
	return &AppCredentials{
		AppID:         strconv.FormatInt(out.ID, 10),
		Slug:          out.Slug,
		Name:          out.Name,
		Owner:         out.Owner.Login,
		HTMLURL:       out.HTMLURL,
		PrivateKey:    out.PEM,
		WebhookSecret: out.WebhookSecret,
		ClientID:      out.ClientID,
		ClientSecret:  out.ClientSecret,
	}, nil
}

var permissionLevel = map[string]int{"": 0, "none": 0, "read": 1, "write": 2, "admin": 3}

// missingPermissions compares granted permissions with requiredPermissions.
func missingPermissions(granted map[string]string) []string {
	var missing []string
	for _, p := range requiredPermissions {
		got := granted[p.name]
		if permissionLevel[got] < permissionLevel[p.level] {
			if got == "" {
				got = "none"
			}
			missing = append(missing, fmt.Sprintf("%s:%s (has %s)", p.name, p.level, got))
		}
	}
	return missing
}

// Check verifies that GitHub is reachable with the App's key and that the
// App can do what kōjō needs. It returns one joined error naming every
// problem: a missing webhook secret, each permission the App lacks, each
// event it is not subscribed to, and each installation that has not
// accepted the App's current permissions.
func (f *Forge) Check(ctx context.Context) error {
	app, err := f.app(ctx)
	if err != nil {
		return fmt.Errorf("github: cannot authenticate as App %s: %w", f.appID, err)
	}
	var errs []error
	if len(f.secret) == 0 {
		errs = append(errs, errors.New("github: webhook_secret is empty: every delivery is rejected"))
	}
	for _, m := range missingPermissions(app.Permissions) {
		errs = append(errs, fmt.Errorf("github: the App lacks the permission %s", m))
	}
	for _, e := range handledEvents {
		if !slices.Contains(app.Events, e) {
			errs = append(errs, fmt.Errorf("github: the App is not subscribed to the %s event", e))
		}
	}
	installs, err := f.installations(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("github: listing installations: %w", err))
	}
	for _, inst := range installs {
		if inst.SuspendedAt != nil {
			continue
		}
		for _, m := range missingPermissions(inst.Permissions) {
			errs = append(errs, fmt.Errorf("github: the installation on %s has not accepted the permission %s", inst.Account.Login, m))
		}
	}
	return errors.Join(errs...)
}
