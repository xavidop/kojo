package config

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Alerts are the sources of production alerts kōjō takes work from: an
// alert rule (a Sentry issue alert, a Datadog Error Tracking monitor) that
// fires for an error starts a session on the repository the repos object
// maps the error's project or service to (alerts), which reproduces the
// error and fixes it in a draft pull request.
type Alerts struct {
	Sentry  *Sentry  `yaml:"sentry,omitempty" json:"sentry,omitempty"`
	Datadog *Datadog `yaml:"datadog,omitempty" json:"datadog,omitempty"`
}

// Sentry is a Sentry organization (sentry.io or self-hosted), reached
// through an internal integration of its own. Alert rules send their
// webhooks to <public_url>/webhooks/sentry.
type Sentry struct {
	// BaseURL is Sentry's address: https://sentry.io (the default), a
	// region's (https://de.sentry.io), or a self-hosted install's.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	// Org is the organization's slug, as in its URLs. Alerts of another
	// organization are ignored.
	Org string `yaml:"org" json:"org"`
	// ClientSecret is the internal integration's Client Secret: Sentry
	// signs every webhook with it. Deliveries whose Sentry-Hook-Signature
	// does not verify are refused.
	ClientSecret string `yaml:"client_secret" json:"client_secret"`
	// Token is a token of the internal integration, with Issue & Event:
	// Read. kōjō reads an alert's issue with it (its status and counts).
	Token string `yaml:"token" json:"token"`
}

// DefaultSentryURL is where Sentry is when base_url is not set.
const DefaultSentryURL = "https://sentry.io"

// Datadog is a Datadog organization's Error Tracking, on one of Datadog's
// sites. An Error Tracking monitor notifies a webhook of Datadog's Webhooks
// integration, which sends <public_url>/webhooks/datadog the monitor's IDs
// and scope; kōjō reads the issue and its stack trace with the keys.
type Datadog struct {
	// Site is the organization's Datadog site: datadoghq.com (the
	// default), us3.datadoghq.com, us5.datadoghq.com, datadoghq.eu,
	// ap1.datadoghq.com, ap2.datadoghq.com, uk1.datadoghq.com,
	// ddog-gov.com or us2.ddog-gov.com. The API is at api.<site>.
	Site string `yaml:"site,omitempty" json:"site,omitempty"`
	// APIKey is an API key of the organization, sent as DD-API-KEY.
	APIKey string `yaml:"api_key" json:"api_key"`
	// AppKey is an application key with the error_tracking_read
	// permission, sent as DD-APPLICATION-KEY. kōjō reads issues with it
	// and writes nothing.
	AppKey string `yaml:"app_key" json:"app_key"`
	// WebhookSecret is what the webhook sends in its
	// X-Kojo-Webhook-Secret header, at least 32 bytes. Datadog does not
	// sign webhooks: a delivery without this value is refused.
	WebhookSecret string `yaml:"webhook_secret" json:"webhook_secret"`
	// BaseURL replaces https://api.<site>, for a proxy or a test.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
}

// DefaultDatadogSite is the site when site is not set.
const DefaultDatadogSite = "datadoghq.com"

// datadogSites are Datadog's sites and the address of each one's web app
// (docs.datadoghq.com/getting_started/site and the servers of Datadog's
// OpenAPI description, read 2026-12-04).
var datadogSites = map[string]string{
	"datadoghq.com":     "https://app.datadoghq.com",
	"us3.datadoghq.com": "https://us3.datadoghq.com",
	"us5.datadoghq.com": "https://us5.datadoghq.com",
	"datadoghq.eu":      "https://app.datadoghq.eu",
	"ap1.datadoghq.com": "https://ap1.datadoghq.com",
	"ap2.datadoghq.com": "https://ap2.datadoghq.com",
	"uk1.datadoghq.com": "https://uk1.datadoghq.com",
	"ddog-gov.com":      "https://app.ddog-gov.com",
	"us2.ddog-gov.com":  "https://us2.ddog-gov.com",
}

// DatadogSites lists Datadog's sites, sorted.
func DatadogSites() []string {
	out := make([]string, 0, len(datadogSites))
	for s := range datadogSites {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// APIURL is where kōjō calls Datadog's API: base_url, or https://api.<site>.
func (d Datadog) APIURL() string {
	if d.BaseURL != "" {
		return strings.TrimRight(d.BaseURL, "/")
	}
	return "https://api." + d.site()
}

// AppURL is the address of the site's web app, where monitors are.
func (d Datadog) AppURL() string {
	if u, ok := datadogSites[d.site()]; ok {
		return u
	}
	return "https://app." + d.site()
}

func (d Datadog) site() string {
	if d.Site == "" {
		return DefaultDatadogSite
	}
	return d.Site
}

// MinWebhookSecret is the shortest Datadog webhook_secret kōjō takes, in
// bytes.
const MinWebhookSecret = 32

// Alert source names.
const (
	AlertSentry  = "sentry"
	AlertDatadog = "datadog"
)

// Modes of a repository's alert source.
const (
	// AlertModeFix runs a session that may change code: the result is a
	// draft pull request.
	AlertModeFix = "fix"
	// AlertModeReport runs a read-only session: the result is a report.
	AlertModeReport = "report"
)

// Bounds of an alert source's sessions a day.
const (
	DefaultAlertsPerDay = 10
	MaxAlertsPerDay     = 100
)

// AlertSourceNames lists the configured alert sources.
func (b *Boot) AlertSourceNames() []string {
	var out []string
	if b.Alerts.Sentry != nil {
		out = append(out, AlertSentry)
	}
	if b.Alerts.Datadog != nil {
		out = append(out, AlertDatadog)
	}
	return out
}

// applyAlertDefaults fills in Sentry's base_url and Datadog's site, and
// drops a base_url's trailing slash.
func (b *Boot) applyAlertDefaults() {
	if s := b.Alerts.Sentry; s != nil {
		if s.BaseURL == "" {
			s.BaseURL = DefaultSentryURL
		}
		s.BaseURL = strings.TrimRight(s.BaseURL, "/")
	}
	if d := b.Alerts.Datadog; d != nil {
		if d.Site == "" {
			d.Site = DefaultDatadogSite
		}
		d.BaseURL = strings.TrimRight(d.BaseURL, "/")
	}
}

// slugRE is a Sentry organization or project slug.
var slugRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

// validateAlerts checks the alerts section of kojo.yaml.
func (b *Boot) validateAlerts() []error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if s := b.Alerts.Sentry; s != nil {
		if s.Org == "" || s.ClientSecret == "" || s.Token == "" {
			bad("alerts.sentry needs org, client_secret and token")
		}
		if s.Org != "" && !slugRE.MatchString(s.Org) {
			bad("alerts.sentry.org %q is not an organization slug", s.Org)
		}
		// The token goes to base_url on every call.
		if msg := b.badAlertURL(s.BaseURL); msg != "" {
			bad("alerts.sentry.base_url %q %s", shownURL(s.BaseURL), msg)
		}
	}
	if d := b.Alerts.Datadog; d != nil {
		if d.APIKey == "" || d.AppKey == "" || d.WebhookSecret == "" {
			bad("alerts.datadog needs api_key, app_key and webhook_secret")
		}
		if _, ok := datadogSites[d.Site]; !ok {
			bad("alerts.datadog.site %q is not a Datadog site: it is one of %s", d.Site, strings.Join(DatadogSites(), ", "))
		}
		// Datadog does not sign deliveries: the secret is a webhook's only
		// proof, so it must not be guessable.
		if d.WebhookSecret != "" && len(d.WebhookSecret) < MinWebhookSecret {
			bad("alerts.datadog.webhook_secret is %d bytes; it needs at least %d (openssl rand -hex 32 makes one)",
				len(d.WebhookSecret), MinWebhookSecret)
		}
		// The keys go to base_url on every call.
		if d.BaseURL != "" {
			if msg := b.badAlertURL(d.BaseURL); msg != "" {
				bad("alerts.datadog.base_url %q %s", shownURL(d.BaseURL), msg)
			}
		}
	}
	if len(b.AlertSourceNames()) > 0 {
		if u, err := url.Parse(b.Server.PublicURL); err == nil && u.Scheme != "https" && !b.Dev {
			bad("alerts need an https server.public_url: the sources deliver webhooks to it")
		}
	}
	return errs
}

// schemeRE is a URL's scheme and //, as written.
var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// shownURL is a base_url as an error names it: without its user
// information, which may be a credential, whether or not it parses.
// Everything between the scheme and the last @ goes, so a password with
// an @ or a / in it, or a URL without a scheme, shows none of it.
func shownURL(raw string) string {
	at := strings.LastIndex(raw, "@")
	if at < 0 {
		return raw
	}
	return schemeRE.FindString(raw[:at]) + "…@" + raw[at+1:]
}

// badAlertURL says what is wrong with a source's base_url, or "".
func (b *Boot) badAlertURL(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
		return "is not an http(s) URL"
	case u.RawQuery != "" || u.Fragment != "":
		return "has a query or a fragment"
	case u.Scheme != "https" && !b.Dev:
		return "must be https (http needs dev: true)"
	}
	return ""
}

// redacted returns a copy with every secret masked.
func (a Alerts) redacted(mask func(*string)) Alerts {
	c := a
	if a.Sentry != nil {
		s := *a.Sentry
		mask(&s.ClientSecret)
		mask(&s.Token)
		c.Sentry = &s
	}
	if a.Datadog != nil {
		d := *a.Datadog
		mask(&d.APIKey)
		mask(&d.AppKey)
		mask(&d.WebhookSecret)
		c.Datadog = &d
	}
	return c
}

// AlertSource names the alerts that are work on a repository: those of one
// project of a source, optionally of one environment.
type AlertSource struct {
	// Source is sentry or datadog.
	Source string `json:"source" yaml:"source"`
	// Project is the project's slug on Sentry, or the service's name on
	// Datadog.
	Project string `json:"project" yaml:"project"`
	// Environment narrows the source to the alerts of one environment
	// (production). Empty takes every environment.
	Environment string `json:"environment,omitempty" yaml:"environment,omitempty"`
	// Skill is the skill each session runs. Empty lets the orchestrator
	// choose, which usually reproduces the error, then fixes it.
	Skill string `json:"skill,omitempty" yaml:"skill,omitempty"`
	// Mode is fix (the default: the session may change code, and its pull
	// request is always a draft) or report (a read-only session that
	// reports what it found).
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
	// Notify is the chat channel that gets each session's outcome: a
	// channel ID, or surface:channel. Empty leaves the outcome in the
	// dashboard.
	Notify string `json:"notify,omitempty" yaml:"notify,omitempty"`
	// MaxPerDay bounds the sessions this source starts in 24 hours: 1 to
	// 100, or 0 for the default of 10.
	MaxPerDay int `json:"max_per_day,omitempty" yaml:"max_per_day,omitempty"`
}

// ModeOrDefault is the source's mode, fix when unset.
func (a AlertSource) ModeOrDefault() string {
	if a.Mode == "" {
		return AlertModeFix
	}
	return a.Mode
}

// MaxPerDayOrDefault is the source's daily bound, 10 when unset.
func (a AlertSource) MaxPerDayOrDefault() int {
	if a.MaxPerDay <= 0 {
		return DefaultAlertsPerDay
	}
	return a.MaxPerDay
}

// serviceRE is a Datadog service name, which is a tag's value: a letter,
// then letters, digits and _ - : . /, at most 200 characters.
var serviceRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:/-]{0,199}$`)

// DatadogTag reports whether s has the shape kōjō takes for a Datadog
// service or environment, a tag's value: a letter, then letters, digits
// and _ - : . /, at most 200 characters. It has no space, control or
// format character.
func DatadogTag(s string) bool { return serviceRE.MatchString(s) }

// alertSkillRE is a skill name, as the skills package checks it.
var alertSkillRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// validateAlertSources checks one repository's alert sources.
func validateAlertSources(id string, list []AlertSource) error {
	for i, s := range list {
		where := fmt.Sprintf("repository %s: alerts[%d]", id, i)
		switch {
		case s.Source != AlertSentry && s.Source != AlertDatadog:
			return fmt.Errorf("%s: source %q is not sentry or datadog", where, s.Source)
		case s.Project == "":
			return fmt.Errorf("%s: needs a project (a Sentry project's slug, a Datadog service's name)", where)
		case s.Source == AlertSentry && !slugRE.MatchString(s.Project):
			return fmt.Errorf("%s: project %q is not a project slug", where, s.Project)
		case s.Source == AlertDatadog && !serviceRE.MatchString(s.Project):
			return fmt.Errorf("%s: project %q is not a Datadog service name", where, s.Project)
		case s.Environment != "" && strings.TrimSpace(s.Environment) == "":
			return fmt.Errorf("%s: environment is blank", where)
		case s.Skill != "" && !alertSkillRE.MatchString(s.Skill):
			return fmt.Errorf("%s: skill %q is not a skill name", where, s.Skill)
		case s.Mode != "" && s.Mode != AlertModeFix && s.Mode != AlertModeReport:
			return fmt.Errorf("%s: mode %q is not fix or report", where, s.Mode)
		case s.MaxPerDay < 0 || s.MaxPerDay > MaxAlertsPerDay:
			return fmt.Errorf("%s: max_per_day is %d; it is 1 to %d, or 0 for the default of %d", where, s.MaxPerDay, MaxAlertsPerDay, DefaultAlertsPerDay)
		case s.Notify != "" && !validNotify(s.Notify):
			return fmt.Errorf("%s: notify %q is not a channel (a channel ID, or surface:channel)", where, s.Notify)
		}
		for j := range i {
			o := list[j]
			// Compared as alerts are matched: without case.
			if o.Source == s.Source && strings.EqualFold(o.Project, s.Project) && strings.EqualFold(o.Environment, s.Environment) {
				return fmt.Errorf("%s repeats alerts[%d]: the same source, project and environment", where, j)
			}
		}
	}
	return nil
}

// validNotify reports whether s names a chat channel: no blanks, and with a
// surface prefix, a channel after it.
func validNotify(s string) bool {
	if strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	before, after, found := strings.Cut(s, ":")
	return before != "" && (!found || after != "")
}
