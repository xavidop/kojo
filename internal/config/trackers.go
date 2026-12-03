package config

import (
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
)

// Trackers are the issue trackers kōjō takes work from: a ticket assigned
// to kōjō's account, a comment that mentions it, or a label added to a
// ticket starts a session on the repository the ticket maps to (the repos
// object's tickets), and the result is posted on the ticket.
type Trackers struct {
	Linear *Linear `yaml:"linear,omitempty" json:"linear,omitempty"`
	Jira   *Jira   `yaml:"jira,omitempty" json:"jira,omitempty"`
	Asana  *Asana  `yaml:"asana,omitempty" json:"asana,omitempty"`
}

// TrackerStatus names the statuses a ticket is moved to as its session
// goes on. Each is off when empty, which is the default.
type TrackerStatus struct {
	// Started is the status a ticket moves to when a session that may
	// change code is queued for it ("In Progress").
	Started string `yaml:"started,omitempty" json:"started,omitempty"`
	// Review is the status a ticket moves to when its session opens a pull
	// request ("In Review").
	Review string `yaml:"review,omitempty" json:"review,omitempty"`
}

// Linear is a Linear workspace, reached with the API key of the Linear user
// kōjō acts as. Webhooks come to <public_url>/webhooks/linear.
type Linear struct {
	// APIKey is a personal API key of kōjō's Linear user (Settings,
	// Security & access). Tickets are assigned to and mentions name that
	// user.
	APIKey string `yaml:"api_key" json:"api_key"`
	// WebhookSecret is the signing secret Linear shows on the webhook's
	// page. Deliveries whose Linear-Signature does not verify are refused.
	WebhookSecret string `yaml:"webhook_secret" json:"webhook_secret"`
	// Labels start work when added to an issue, or when an issue is
	// created with one.
	Labels []string `yaml:"labels,omitempty" json:"labels,omitempty"`
	// Status moves an issue through its team's workflow states, by name.
	Status TrackerStatus `yaml:"status,omitempty" json:"status,omitempty"`
	// Users maps a Linear user ID to the email of that person's entry in
	// the rbac object, for a person whose Linear address is not that one.
	// Everyone else is known by the email Linear reports.
	Users map[string]string `yaml:"users,omitempty" json:"users,omitempty"`
	// APIURL overrides https://api.linear.app/graphql (a mock in tests).
	APIURL string `yaml:"api_url,omitempty" json:"api_url,omitempty"`
}

// Jira is a Jira Cloud site, reached with the API token of the Atlassian
// account kōjō acts as. Webhooks come to <public_url>/webhooks/jira.
type Jira struct {
	// BaseURL is the site's address, such as https://acme.atlassian.net.
	BaseURL string `yaml:"base_url" json:"base_url"`
	// Email is the address of kōjō's Atlassian account, which signs in
	// with APIToken.
	Email string `yaml:"email" json:"email"`
	// APIToken is an API token of that account (without scopes: a scoped
	// token only works through api.atlassian.com).
	APIToken string `yaml:"api_token" json:"api_token"`
	// WebhookSecret is the secret of the webhook (Jira settings, System,
	// WebHooks). Jira signs each delivery with it (X-Hub-Signature);
	// deliveries that are not signed with it are refused.
	WebhookSecret string `yaml:"webhook_secret" json:"webhook_secret"`
	// Labels start work when added to an issue, or when an issue is
	// created with one.
	Labels []string `yaml:"labels,omitempty" json:"labels,omitempty"`
	// Status moves an issue through its workflow: the transition to the
	// status of that name is made.
	Status TrackerStatus `yaml:"status,omitempty" json:"status,omitempty"`
	// Users maps an Atlassian account ID to the email of that person's
	// entry in the rbac object. Jira gives a bot no email it can rely on,
	// so this is how a person gets a role; anyone else's requests are
	// read-only.
	Users map[string]string `yaml:"users,omitempty" json:"users,omitempty"`
}

// Asana is an Asana workspace, reached with the token of the Asana user or
// service account kōjō acts as. Webhooks come to <public_url>/webhooks/asana;
// kojo setup asana creates them.
type Asana struct {
	// Token is a personal access token of kōjō's Asana user, or a service
	// account's token.
	Token string `yaml:"token" json:"token"`
	// WebhookSecrets are the secrets of kōjō's webhooks, one per project
	// (Asana gives each webhook its own, once, when it is created; kojo
	// setup asana writes them to a file). A delivery signed with none of
	// them is refused.
	WebhookSecrets []string `yaml:"webhook_secrets,omitempty" json:"webhook_secrets,omitempty"`
	// Status moves a task to the section of that name in its project.
	Status TrackerStatus `yaml:"status,omitempty" json:"status,omitempty"`
	// Users maps an Asana user ID (gid) to the email of that person's entry
	// in the rbac object. Asana does not say whether the address it reports
	// was verified, so this is how a person gets a role; anyone else's
	// requests are read-only.
	Users map[string]string `yaml:"users,omitempty" json:"users,omitempty"`
	// APIURL overrides https://app.asana.com/api/1.0 (a mock in tests).
	APIURL string `yaml:"api_url,omitempty" json:"api_url,omitempty"`
}

// Tracker names.
const (
	TrackerLinear = "linear"
	TrackerJira   = "jira"
	TrackerAsana  = "asana"
)

// TrackerNames lists the configured trackers.
func (b *Boot) TrackerNames() []string {
	var out []string
	if b.Trackers.Linear != nil {
		out = append(out, TrackerLinear)
	}
	if b.Trackers.Jira != nil {
		out = append(out, TrackerJira)
	}
	if b.Trackers.Asana != nil {
		out = append(out, TrackerAsana)
	}
	return out
}

// validateTrackers checks the trackers section of kojo.yaml.
func (b *Boot) validateTrackers() []error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	urlOK := func(field, raw string) {
		if raw == "" {
			return
		}
		u, err := url.Parse(raw)
		switch {
		case err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
			bad("%s %q is not an http(s) URL", field, raw)
		case u.Scheme != "https" && !b.Dev:
			bad("%s %q must be https (http needs dev: true)", field, raw)
		}
	}
	users := func(field string, m map[string]string) {
		for id, email := range m {
			if strings.TrimSpace(id) == "" {
				bad("%s: an empty account ID", field)
			}
			if a, err := mail.ParseAddress(email); err != nil || a.Address != email {
				bad("%s: account %s is mapped to %q, which is not an email address", field, id, email)
			}
		}
	}
	labels := func(field string, list []string) {
		for _, l := range list {
			if strings.TrimSpace(l) == "" {
				bad("%s: a label is empty", field)
			}
		}
	}
	if l := b.Trackers.Linear; l != nil {
		if l.APIKey == "" || l.WebhookSecret == "" {
			bad("trackers.linear needs api_key and webhook_secret")
		}
		labels("trackers.linear.labels", l.Labels)
		users("trackers.linear.users", l.Users)
		urlOK("trackers.linear.api_url", l.APIURL)
	}
	if j := b.Trackers.Jira; j != nil {
		if j.BaseURL == "" || j.Email == "" || j.APIToken == "" || j.WebhookSecret == "" {
			bad("trackers.jira needs base_url, email, api_token and webhook_secret")
		}
		urlOK("trackers.jira.base_url", j.BaseURL)
		labels("trackers.jira.labels", j.Labels)
		for id := range j.Users {
			if !jiraAccountRE.MatchString(id) {
				bad("trackers.jira.users: %q is not an Atlassian account ID", id)
			}
		}
		users("trackers.jira.users", j.Users)
	}
	if a := b.Trackers.Asana; a != nil {
		if a.Token == "" {
			bad("trackers.asana needs token")
		}
		for i, s := range a.WebhookSecrets {
			if strings.TrimSpace(s) == "" {
				bad("trackers.asana.webhook_secrets[%d] is empty", i)
			}
		}
		for id := range a.Users {
			if !digitsRE.MatchString(id) {
				bad("trackers.asana.users: %q is not an Asana user ID (digits only)", id)
			}
		}
		users("trackers.asana.users", a.Users)
		urlOK("trackers.asana.api_url", a.APIURL)
	}
	if len(b.TrackerNames()) > 0 {
		if u, err := url.Parse(b.Server.PublicURL); err == nil && u.Scheme != "https" && !b.Dev {
			bad("trackers need an https server.public_url: Linear, Jira and Asana deliver webhooks over https only")
		}
	}
	return errs
}

// jiraAccountRE is an Atlassian account ID: "1-128 characters long, and may
// contain alphanumeric characters, as well as - and : characters".
var jiraAccountRE = regexp.MustCompile(`^[A-Za-z0-9:-]{1,128}$`)

var digitsRE = regexp.MustCompile(`^[0-9]+$`)

// redacted returns a copy with every secret masked.
func (t Trackers) redacted(mask func(*string)) Trackers {
	c := t
	if t.Linear != nil {
		l := *t.Linear
		mask(&l.APIKey)
		mask(&l.WebhookSecret)
		c.Linear = &l
	}
	if t.Jira != nil {
		j := *t.Jira
		mask(&j.APIToken)
		mask(&j.WebhookSecret)
		c.Jira = &j
	}
	if t.Asana != nil {
		a := *t.Asana
		mask(&a.Token)
		a.WebhookSecrets = append([]string(nil), t.Asana.WebhookSecrets...)
		for i := range a.WebhookSecrets {
			mask(&a.WebhookSecrets[i])
		}
		c.Asana = &a
	}
	return c
}

// TicketSource names the tickets of an issue tracker that are work on a
// repository: a Linear team or project, a Jira project, an Asana project,
// optionally narrowed to the tickets with one label.
type TicketSource struct {
	// Tracker is linear, jira or asana.
	Tracker string `json:"tracker" yaml:"tracker"`
	// Team is a Linear team's key (ENG). Linear only.
	Team string `json:"team,omitempty" yaml:"team,omitempty"`
	// Project is a Linear project's name or ID, a Jira project's key
	// (PAY), or an Asana project's ID (the number in its URL).
	Project string `json:"project,omitempty" yaml:"project,omitempty"`
	// Label narrows the source to the tickets that carry this label (on
	// Asana, this tag): how two repositories share one team or project.
	Label string `json:"label,omitempty" yaml:"label,omitempty"`
}

// validateTickets checks one repository's ticket sources.
func validateTickets(id string, list []TicketSource) error {
	for i, s := range list {
		where := fmt.Sprintf("repository %s: tickets[%d]", id, i)
		switch s.Tracker {
		case TrackerLinear:
			if s.Team == "" && s.Project == "" {
				return fmt.Errorf("%s: a Linear source needs a team (its key) or a project", where)
			}
		case TrackerJira:
			if s.Project == "" || s.Team != "" {
				return fmt.Errorf("%s: a Jira source needs a project (its key) and no team", where)
			}
		case TrackerAsana:
			if !digitsRE.MatchString(s.Project) || s.Team != "" {
				return fmt.Errorf("%s: an Asana source needs a project ID (digits) and no team", where)
			}
		default:
			return fmt.Errorf("%s: tracker %q is not linear, jira or asana", where, s.Tracker)
		}
	}
	return nil
}
