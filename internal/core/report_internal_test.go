package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// fakeReports records what the core asked of the report service.
type fakeReports struct {
	url                  string
	err                  error
	calls                int
	public, confidential bool
}

func (f *fakeReports) For(_ context.Context, _ *store.Session, public, confidential bool) (string, error) {
	f.calls++
	f.public, f.confidential = public, confidential
	return f.url, f.err
}

// reportURL is a link as long as the report service makes them.
const reportURL = "https://kojo.example/r/AQKA4NzWBnNlc18wMWp4M2s5cTJiN2M1ZDhlMGYxZzJoM2o0a6Hn0dW8pW6Rdu1sIa3EXw"

// A pull request's description links each block to its step on the
// report, and names both the dashboard and the report at its end.
func TestPRBodyLinksTheReport(t *testing.T) {
	t.Parallel()
	parts := []repoChange{{diff: &diffInfo{}}}
	dec := decision{actDraftPR, "draft pull requests only"}

	r := provenanceRun(2, "Counted with the filter.")
	r.shared = &reportLink{url: reportURL}
	body := r.prBody(dec, parts, 0)
	assert.Contains(t, body, "by the step of [the session's report]("+reportURL+") that last wrote it")
	assert.Contains(t, body, "[step 7]("+reportURL+"#step-7)")
	assert.Contains(t, body, "[step 9]("+reportURL+"#step-9)")
	assert.NotContains(t, body, "?step=", "no block links the dashboard")
	assert.Contains(t, body, "[Session ses_1](https://kojo.example/sessions/ses_1) · [Read-only report]("+reportURL+"), no sign-in needed")
	assert.True(t, strings.HasSuffix(body, footer("ses_1")))

	// Without a report, the dashboard as before.
	plain := provenanceRun(2, "Counted with the filter.")
	body = plain.prBody(dec, parts, 0)
	assert.Contains(t, body, "[step 7](https://kojo.example/sessions/ses_1?step=stp_a)")
	assert.NotContains(t, body, "/r/")
	assert.NotContains(t, body, "Read-only report")
}

// The report's links make each block's link longer: the description still
// keeps within the forge's limit, the provenance section gives way first,
// and the closing links stay whole.
func TestPRBodyWithReportLinksKeepsTheBound(t *testing.T) {
	t.Parallel()
	parts := []repoChange{{diff: &diffInfo{}}}
	dec := decision{actDraftPR, "draft pull requests only"}
	closing := "[Read-only report](" + reportURL + "), no sign-in needed"
	for name, r := range map[string]*run{
		"many files":          provenanceRun(2000, "short"),
		"a long summary":      provenanceRun(300, strings.Repeat("s", maxPRBody-3000)),
		"a summary too long":  provenanceRun(300, strings.Repeat("ü", maxPRBody)),
		"no summary, a block": provenanceRun(1, ""),
	} {
		r.shared = &reportLink{url: reportURL}
		body := r.prBody(dec, parts, 0)
		assert.LessOrEqual(t, len(body), maxPRBody, name)
		assert.Contains(t, body, closing, name)
		assert.True(t, strings.HasSuffix(body, footer("ses_1")), name)
	}
}

func TestPrepareReport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	newRun := func(rep ReportLinks) *run {
		r := provenanceRun(1, "")
		r.e.Reports = rep
		r.log = slog.New(slog.NewTextHandler(io.Discard, nil))
		r.set = &skills.Set{Skills: map[string]*skills.Skill{
			"fix-bug":        {Name: "fix-bug"},
			"security-audit": {Name: "security-audit", Confidential: true},
		}}
		r.st.CloneURL = "https://github.com/acme/api.git"
		return r
	}

	f := &fakeReports{url: reportURL}
	r := newRun(f)
	r.st.Results = []SkillResult{{Skill: "fix-bug"}}
	r.prepareReport(ctx)
	r.prepareReport(ctx)
	assert.Equal(t, 1, f.calls, "one link per run")
	assert.True(t, f.public)
	assert.False(t, f.confidential)
	assert.Equal(t, reportURL, r.reportURL())

	f = &fakeReports{}
	r = newRun(f)
	r.st.Private = true
	r.st.Results = []SkillResult{{Skill: "security-audit"}}
	r.prepareReport(ctx)
	assert.False(t, f.public)
	assert.True(t, f.confidential, "a session that ran a confidential skill says so")
	assert.Empty(t, r.reportURL())

	// A failing service leaves the dashboard links.
	r = newRun(&fakeReports{err: errors.New("database down")})
	r.prepareReport(ctx)
	assert.Empty(t, r.reportURL())
	assert.Contains(t, r.replayURL("stp_a"), "/sessions/ses_1?step=stp_a")

	// No service: nothing asked.
	r = newRun(nil)
	r.prepareReport(ctx)
	assert.Empty(t, r.reportURL())
}

func TestPublicSession(t *testing.T) {
	t.Parallel()
	checkpoint := func(st state) json.RawMessage {
		b, err := json.Marshal(st)
		require.NoError(t, err)
		return b
	}
	public := state{CloneURL: "https://github.com/acme/api.git"}
	for name, c := range map[string]struct {
		ses  store.Session
		want bool
	}{
		"a public repository":           {store.Session{Checkpoint: checkpoint(public)}, true},
		"a private repository":          {store.Session{Checkpoint: checkpoint(state{CloneURL: "x", Private: true})}, false},
		"a repository never read":       {store.Session{Checkpoint: checkpoint(state{})}, false},
		"no checkpoint":                 {store.Session{}, false},
		"a checkpoint that is not JSON": {store.Session{Checkpoint: json.RawMessage("{")}, false},
		"a private linked repository": {store.Session{Checkpoint: checkpoint(state{CloneURL: "x",
			Linked: []linkedRepo{{Name: "web", Private: true}}})}, false},
		"a private linked repository that was skipped": {store.Session{Checkpoint: checkpoint(state{CloneURL: "x",
			Linked: []linkedRepo{{Name: "web", Private: true, Skipped: "private"}}})}, true},
		"a dry run with a reference": {store.Session{Request: store.Request{DryRun: true}, Checkpoint: checkpoint(state{CloneURL: "x",
			References: []reference{{Name: "sdk", Repo: "github/acme/sdk"}}})}, false},
		"a published session with a reference": {store.Session{Checkpoint: checkpoint(state{CloneURL: "x",
			References: []reference{{Name: "sdk", Repo: "github/acme/sdk"}}})}, true},
	} {
		assert.Equal(t, c.want, PublicSession(&c.ses), name)
	}
}
