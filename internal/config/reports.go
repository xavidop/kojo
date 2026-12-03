package config

import (
	"errors"
	"fmt"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// ObjReports is ReportSettings: which sessions may have a shareable report.
// A repository's object overrides the org's, key by key.
const ObjReports = "settings/reports"

// Report modes.
const (
	// ReportsOff makes no report for any session.
	ReportsOff = "off"
	// ReportsPublicRepos makes reports only for sessions on a repository
	// that was public when the session ran.
	ReportsPublicRepos = "public_repos"
	// ReportsAll makes reports for sessions on any repository, private
	// ones included: such a report is as private as its link.
	ReportsAll = "all"
)

// ReportModes are the values of ReportSettings.Mode.
var ReportModes = []string{ReportsOff, ReportsPublicRepos, ReportsAll}

// Bounds of a report link's lifetime.
const (
	DefaultReportTTL = 30 * 24 * time.Hour
	MinReportTTL     = time.Hour
	MaxReportTTL     = 365 * 24 * time.Hour
)

// ReportSettings decides which sessions may have a shareable report: a
// read-only, redacted page of the session that anyone with its link can
// open, without signing in. Pull request descriptions link it, and
// operators share it from the dashboard. Only an admin edits it.
type ReportSettings struct {
	// Mode is off, public_repos (the default: sessions on a public
	// repository only) or all (private repositories too).
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
	// TTL is how long a new link works: default 720h (30 days), at least
	// 1h, at most 8760h (a year). A link keeps the expiry it was made with.
	TTL Duration `json:"ttl,omitempty" yaml:"ttl,omitempty"`
}

// ModeOrDefault is the mode, public_repos when unset.
func (r ReportSettings) ModeOrDefault() string {
	if r.Mode == "" {
		return ReportsPublicRepos
	}
	return r.Mode
}

// Lifetime is the TTL, the default when unset.
func (r ReportSettings) Lifetime() time.Duration {
	if r.TTL == 0 {
		return DefaultReportTTL
	}
	return r.TTL.D()
}

// Validate checks the mode and the TTL.
func (r ReportSettings) Validate() error {
	var errs []error
	switch r.Mode {
	case "", ReportsOff, ReportsPublicRepos, ReportsAll:
	default:
		errs = append(errs, fmt.Errorf("mode %q is not off, public_repos or all", r.Mode))
	}
	if r.TTL != 0 && (r.TTL.D() < MinReportTTL || r.TTL.D() > MaxReportTTL) {
		errs = append(errs, fmt.Errorf("ttl %s is not between %s and %s", r.TTL.D(), MinReportTTL, MaxReportTTL))
	}
	return errors.Join(errs...)
}

// overlay applies a repository's settings over the org's, key by key.
func (r *ReportSettings) overlay(repo ReportSettings) {
	if repo.Mode != "" {
		r.Mode = repo.Mode
	}
	if repo.TTL != 0 {
		r.TTL = repo.TTL
	}
}

// Reports returns the report settings of a repository: the org's object,
// with the repository's own keys over it. They are read live, not pinned
// to a session's revisions, so turning reports off applies to every link
// at once.
func (m *Manager) Reports(repo string) ReportSettings {
	var v ReportSettings
	m.get(store.ScopeOrg, ObjReports, &v)
	if repo != "" {
		var over ReportSettings
		if _, ok := m.get(store.RepoScope(repo), ObjReports, &over); ok {
			v.overlay(over)
		}
	}
	return v
}
