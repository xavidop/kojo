package report

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// settings/reports per repository visibility: public_repos (the default)
// opens public repositories only, all opens private ones too, off opens
// none, and unknown visibility counts as private.
func TestDecideByVisibility(t *testing.T) {
	t.Parallel()
	public := Facts{Repo: "github/acme/api", Public: true}
	private := Facts{Repo: "github/acme/secret"}
	cases := []struct {
		mode    string
		public  bool
		private bool
	}{
		{"", true, false},
		{config.ReportsPublicRepos, true, false},
		{config.ReportsAll, true, true},
		{config.ReportsOff, false, false},
	}
	for _, c := range cases {
		set := config.ReportSettings{Mode: c.mode}
		assert.Equal(t, c.public, Decide(set, public) == nil, "mode %q, public repository", c.mode)
		assert.Equal(t, c.private, Decide(set, private) == nil, "mode %q, private repository", c.mode)
	}

	err := Decide(config.ReportSettings{}, private)
	var refused *Refused
	assert.ErrorAs(t, err, &refused)
	assert.Contains(t, refused.Reason, "github/acme/secret")
	assert.Contains(t, Decide(config.ReportSettings{Mode: config.ReportsOff}, public).Error(), "settings/reports is off")
	assert.Error(t, Decide(config.ReportSettings{Mode: config.ReportsAll}, Facts{Public: true}), "a session about no repository")
}

// A confidential session never has a report, whatever the settings say.
func TestDecideRefusesConfidential(t *testing.T) {
	t.Parallel()
	for _, mode := range config.ReportModes {
		f := Facts{Repo: "github/acme/api", Public: true, Confidential: true}
		assert.ErrorContains(t, Decide(config.ReportSettings{Mode: mode}, f), "confidential", mode)
	}
	assert.Error(t, Decide(config.ReportSettings{Mode: config.ReportsAll}, Facts{Repo: "github/acme/api", Public: true, Kind: store.KindImprove}))
}

// A curator's session reads team memory and flags, whose text stays in
// the dashboard, whatever the repository and the mode.
func TestACurateSessionHasNoReport(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{config.ReportsAll, config.ReportsPublicRepos} {
		err := Decide(config.ReportSettings{Mode: mode}, Facts{Repo: "github/acme/api", Public: true, Kind: store.KindCurate})
		assert.ErrorContains(t, err, "curator session", mode)
	}
}

func TestConfidentialSessions(t *testing.T) {
	t.Parallel()
	builtin := func(name string) bool { return name == "security-audit" }
	subagent := func(name string, in map[string]any) store.Step {
		b, _ := json.Marshal(in)
		return store.Step{Kind: store.StepSubagent, Name: name, Input: b}
	}
	plain := &store.Session{Request: store.Request{Repo: "github/acme/api"}}

	assert.False(t, confidential(plain, []store.Step{subagent("fix-bug", map[string]any{"task": "x"})}, builtin))
	assert.True(t, confidential(&store.Session{Request: store.Request{Confidential: true}}, nil, builtin),
		"a request the surface marked confidential (a GitLab confidential issue)")
	assert.True(t, confidential(&store.Session{Request: store.Request{Skill: "security-audit"}}, nil, builtin),
		"a request for a confidential skill")
	assert.True(t, confidential(plain, []store.Step{subagent("fix-bug", nil), subagent("audit-v2", map[string]any{"confidential": true})}, builtin),
		"a subagent the core recorded as confidential")
	assert.True(t, confidential(plain, []store.Step{subagent("security-audit", map[string]any{"task": "x"})}, builtin),
		"a session recorded before the flag, by the built-in skill's name")
	assert.False(t, confidential(plain, []store.Step{{Kind: store.StepTool, Name: "security-audit"}}, builtin),
		"only subagent steps name skills")
}
