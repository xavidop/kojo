package bitbucket

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// ListReviewComments lists the comments on lines of a pull request's diff
// (those with an inline position), oldest first: the file, and the line in
// its new version, or in its old one for a comment on a removed line. A
// Bitbucket review has no text of its own (an approval or a request for
// changes is a state, not a comment), so no entry has State set, and the
// API gives no diff hunk.
func (f *Forge) ListReviewComments(ctx context.Context, repo forge.Repo, number int) ([]forge.ReviewComment, error) {
	comments, err := f.prComments(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	var out []forge.ReviewComment
	for _, c := range comments {
		if c.Inline == nil {
			continue
		}
		out = append(out, forge.ReviewComment{
			ID: strconv.FormatInt(c.ID, 10), Author: c.User.login(), Body: c.Content.Raw,
			Path: c.Inline.Path, Line: c.line(), HTMLURL: c.Links.HTML.Href, CreatedAt: c.CreatedOn,
		})
	}
	if len(out) > forge.MaxReviewComments {
		out = out[len(out)-forge.MaxReviewComments:]
	}
	return out, nil
}

const (
	// maxFailedPipelines bounds the failed Pipelines runs whose steps
	// CheckRuns reads, the most recent first.
	maxFailedPipelines = 3
	// maxFailedSteps bounds the failed steps of one run whose log it
	// reads.
	maxFailedSteps = 5
)

// apiPipeline is a Bitbucket Pipelines run.
type apiPipeline struct {
	UUID        string        `json:"uuid"`
	BuildNumber int           `json:"build_number"`
	State       pipelineState `json:"state"`
}

// apiStep is one step of a run. Bitbucket's schema of a step has no name;
// a step that comes without one is called by its place among the failed
// steps.
type apiStep struct {
	UUID  string        `json:"uuid"`
	Name  string        `json:"name"`
	State pipelineState `json:"state"`
}

// pipelineState is the state of a run or a step: COMPLETED with a result
// (SUCCESSFUL, FAILED, ERROR, STOPPED, EXPIRED, NOT_RUN), or one that has
// not finished.
type pipelineState struct {
	Name   string `json:"name"`
	Result *struct {
		Name string `json:"name"`
	} `json:"result"`
}

func (s pipelineState) failed() bool {
	return s.Result != nil && (s.Result.Name == "FAILED" || s.Result.Name == "ERROR")
}

// CheckRuns lists the commit statuses of a commit, each with its
// description. Bitbucket Pipelines reports a run as one of them; for each
// failed run of the commit (at most maxFailedPipelines), each failed step
// (at most maxFailedSteps) is listed too, with the end of its log. A
// repository without Pipelines, or a token without the
// read:pipeline:bitbucket scope, lists the statuses alone.
func (f *Forge) CheckRuns(ctx context.Context, repo forge.Repo, sha string) ([]forge.CheckRun, error) {
	list, err := f.statuses(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	out := make([]forge.CheckRun, 0, len(list))
	for _, s := range list {
		name := s.Name
		if name == "" {
			name = s.Key
		}
		out = append(out, forge.CheckRun{Name: name, State: s.checkState(), URL: s.URL,
			Output: forge.Keep(strings.TrimSpace(s.Description), forge.MaxCheckOutput)})
	}
	steps, err := f.failedSteps(ctx, repo, sha)
	if err != nil {
		f.log.DebugContext(ctx, "bitbucket: no Pipelines logs", "repo", repo.Path, "sha", sha, "err", err)
	}
	return append(out, steps...), nil
}

// failedSteps lists the failed steps of the failed Pipelines runs of a
// commit, with the end of each log.
func (f *Forge) failedSteps(ctx context.Context, repo forge.Repo, sha string) ([]forge.CheckRun, error) {
	q := url.Values{"target.commit.hash": {sha}, "sort": {"-created_on"}}
	runs, err := repoListScan(ctx, f, repo, request{method: http.MethodGet, path: "/pipelines", query: q}, maxFailedPipelines,
		func(p apiPipeline) (bool, bool) { return p.State.failed(), false })
	if err != nil {
		return nil, err
	}
	var out []forge.CheckRun
	for _, run := range runs {
		base := "/pipelines/" + url.PathEscape(run.UUID) + "/steps"
		steps, err := repoListScan(ctx, f, repo, request{method: http.MethodGet, path: base}, maxFailedSteps,
			func(s apiStep) (bool, bool) { return s.State.failed(), false })
		if err != nil {
			return out, err
		}
		for i, s := range steps {
			name := s.Name
			if name == "" {
				name = "step " + strconv.Itoa(i+1)
			}
			log, err := f.stepLog(ctx, repo, base+"/"+url.PathEscape(s.UUID)+"/log")
			if err != nil {
				log = fmt.Sprintf("(the log could not be read: %v)", err)
			}
			out = append(out, forge.CheckRun{
				Name:   fmt.Sprintf("Pipelines #%d: %s", run.BuildNumber, name),
				State:  forge.ChecksFailure,
				Output: forge.Keep(strings.TrimSpace(log), forge.MaxCheckOutput),
			})
		}
	}
	return out, nil
}

// stepLog reads the end of a step's log with a Range request, which
// Bitbucket recommends for logs. A log shorter than the range is read
// whole.
func (f *Forge) stepLog(ctx context.Context, repo forge.Repo, p string) (string, error) {
	rq := request{method: http.MethodGet, path: p, raw: true,
		header: http.Header{"Range": {"bytes=-" + strconv.Itoa(forge.MaxCheckOutput)}}}
	resp, err := f.repoSend(ctx, repo, rq)
	if statusOf(err) == http.StatusRequestedRangeNotSatisfiable {
		rq.header = nil
		resp, err = f.repoSend(ctx, repo, rq)
	}
	if errors.Is(err, forge.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(resp.body), nil
}
