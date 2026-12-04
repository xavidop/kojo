package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Alerts are the sources of production alerts kōjō takes work from: an
// alert rule that fires for an error starts a session on the repository the
// repos object maps the error's project to (alerts), which reproduces the
// error and fixes it in a draft pull request.
type Alerts struct {
	Sentry *Sentry `yaml:"sentry,omitempty" json:"sentry,omitempty"`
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

// Alert source names.
const AlertSentry = "sentry"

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
	return out
}

// applyAlertDefaults fills in base_url and drops its trailing slash.
func (b *Boot) applyAlertDefaults() {
	if s := b.Alerts.Sentry; s != nil {
		if s.BaseURL == "" {
			s.BaseURL = DefaultSentryURL
		}
		s.BaseURL = strings.TrimRight(s.BaseURL, "/")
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
		u, err := url.Parse(s.BaseURL)
		switch {
		case err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
			bad("alerts.sentry.base_url %q is not an http(s) URL", s.BaseURL)
		case u.RawQuery != "" || u.Fragment != "":
			bad("alerts.sentry.base_url %q has a query or a fragment", s.BaseURL)
		case u.Scheme != "https" && !b.Dev:
			bad("alerts.sentry.base_url %q must be https (http needs dev: true)", s.BaseURL)
		}
	}
	if len(b.AlertSourceNames()) > 0 {
		if u, err := url.Parse(b.Server.PublicURL); err == nil && u.Scheme != "https" && !b.Dev {
			bad("alerts need an https server.public_url: Sentry's alert rules deliver webhooks to it")
		}
	}
	return errs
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
	return c
}

// AlertSource names the alerts that are work on a repository: those of one
// project of a source, optionally of one environment.
type AlertSource struct {
	// Source is sentry.
	Source string `json:"source" yaml:"source"`
	// Project is the project's slug on the source.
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

// alertSkillRE is a skill name, as the skills package checks it.
var alertSkillRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// validateAlertSources checks one repository's alert sources.
func validateAlertSources(id string, list []AlertSource) error {
	for i, s := range list {
		where := fmt.Sprintf("repository %s: alerts[%d]", id, i)
		switch {
		case s.Source != AlertSentry:
			return fmt.Errorf("%s: source %q is not sentry", where, s.Source)
		case s.Project == "":
			return fmt.Errorf("%s: needs a project (its slug)", where)
		case !slugRE.MatchString(s.Project):
			return fmt.Errorf("%s: project %q is not a project slug", where, s.Project)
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
