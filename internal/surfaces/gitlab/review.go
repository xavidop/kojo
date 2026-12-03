package gitlab

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// apiDiffNote is a note of a merge request with the place it was written
// on: a comment on a line of the diff has a position.
type apiDiffNote struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	Author    apiUser   `json:"author"`
	System    bool      `json:"system"`
	CreatedAt time.Time `json:"created_at"`
	Position  *struct {
		NewPath string `json:"new_path"`
		OldPath string `json:"old_path"`
		NewLine *int   `json:"new_line"`
		OldLine *int   `json:"old_line"`
	} `json:"position"`
}

// ListReviewComments lists the comments on lines of a merge request's diff,
// oldest first: the notes that have a position. GitLab's review verdict is
// an approval without text, so there is no review summary to list; a
// comment on the merge request itself is ListComments'.
func (f *Forge) ListReviewComments(ctx context.Context, repo forge.Repo, number int) ([]forge.ReviewComment, error) {
	m, err := f.getMR(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	rq := request{
		method: http.MethodGet,
		path:   "/merge_requests/" + strconv.Itoa(number) + "/notes",
		query:  url.Values{"order_by": {"created_at"}, "sort": {"asc"}},
	}
	notes, err := projectList[apiDiffNote](ctx, f, repo, rq, 0)
	if err != nil {
		return nil, err
	}
	var out []forge.ReviewComment
	for _, n := range notes {
		if n.System || n.Position == nil {
			continue
		}
		id := strconv.FormatInt(n.ID, 10)
		c := forge.ReviewComment{ID: id, Author: n.Author.Username, Body: n.Body, Path: n.Position.NewPath, CreatedAt: n.CreatedAt}
		if m.WebURL != "" {
			c.HTMLURL = m.WebURL + "#note_" + id
		}
		switch {
		case n.Position.NewLine != nil:
			c.Line = *n.Position.NewLine
		case n.Position.OldLine != nil:
			// A comment on a removed line.
			c.Path, c.Line = firstNonEmpty(n.Position.OldPath, c.Path), *n.Position.OldLine
		}
		out = append(out, c)
	}
	if len(out) > forge.MaxReviewComments {
		out = out[len(out)-forge.MaxReviewComments:]
	}
	return out, nil
}

// apiJob is one job of GET /pipelines/{id}/jobs.
type apiJob struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Status        string `json:"status"`
	FailureReason string `json:"failure_reason"`
	AllowFailure  bool   `json:"allow_failure"`
	WebURL        string `json:"web_url"`
}

// maxJobLogs bounds the failed jobs whose log CheckRuns reads.
const maxJobLogs = 5

// CheckRuns lists the jobs of a commit's pipelines (the latest pipeline per
// ref and source, as ChecksStatus counts them), and for a failed job its
// failure reason and the end of its log, read from GET /jobs/{id}/trace
// for the first maxJobLogs of them. A commit without pipelines lists its
// commit statuses with their descriptions. A job allowed to fail counts as
// passed, a skipped one too; one that has not finished is pending.
func (f *Forge) CheckRuns(ctx context.Context, repo forge.Repo, sha string) ([]forge.CheckRun, error) {
	type pipeline struct {
		ID     int64  `json:"id"`
		Ref    string `json:"ref"`
		Source string `json:"source"`
	}
	rq := request{
		method: http.MethodGet,
		path:   "/pipelines",
		query:  url.Values{"sha": {sha}, "order_by": {"id"}, "sort": {"desc"}},
	}
	pipelines, err := projectList[pipeline](ctx, f, repo, rq, 0)
	if err != nil {
		return nil, err
	}
	var out []forge.CheckRun
	seen := map[string]bool{}
	logs := 0
	for _, p := range pipelines {
		key := p.Ref + "\x00" + p.Source
		if seen[key] {
			continue
		}
		seen[key] = true
		jobs, err := projectList[apiJob](ctx, f, repo, request{method: http.MethodGet, path: "/pipelines/" + strconv.FormatInt(p.ID, 10) + "/jobs"}, 0)
		if err != nil {
			return nil, err
		}
		for _, j := range jobs {
			run := forge.CheckRun{Name: j.Name, State: jobState(j.Status, j.AllowFailure), URL: j.WebURL}
			if run.State == forge.ChecksFailure {
				var text []string
				if j.FailureReason != "" {
					text = append(text, "failure reason: "+j.FailureReason)
				}
				if logs < maxJobLogs {
					logs++
					if trace, err := f.jobLog(ctx, repo, j.ID); err != nil {
						f.log.WarnContext(ctx, "gitlab: cannot read a job's log", "repo", repo.Path, "job", j.ID, "err", err)
					} else if trace != "" {
						text = append(text, trace)
					}
				}
				run.Output = forge.Keep(strings.Join(text, "\n\n"), forge.MaxCheckOutput)
			}
			out = append(out, run)
		}
	}
	if len(pipelines) > 0 {
		return out, nil
	}

	type status struct {
		Name         string `json:"name"`
		Status       string `json:"status"`
		Description  string `json:"description"`
		TargetURL    string `json:"target_url"`
		AllowFailure bool   `json:"allow_failure"`
	}
	statuses, err := projectList[status](ctx, f, repo, request{method: http.MethodGet, path: "/repository/commits/" + url.PathEscape(sha) + "/statuses"}, 0)
	if err != nil {
		return nil, err
	}
	// The list is newest first: the first status of a name is current.
	for _, s := range statuses {
		if seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		out = append(out, forge.CheckRun{Name: s.Name, State: jobState(s.Status, s.AllowFailure), URL: s.TargetURL,
			Output: forge.Keep(strings.TrimSpace(s.Description), forge.MaxCheckOutput)})
	}
	return out, nil
}

// jobState reads a job's or a commit status's status as ChecksStatus does.
func jobState(status string, allowFailure bool) forge.ChecksState {
	switch status {
	case "success", "skipped":
		return forge.ChecksSuccess
	case "failed", "canceled", "canceling":
		if allowFailure {
			return forge.ChecksSuccess
		}
		return forge.ChecksFailure
	}
	return forge.ChecksPending
}

// logControl matches what a job log carries for terminals: colours, and the
// section markers GitLab's runner writes around each step.
var logControl = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]|section_(?:start|end):[0-9]+:[A-Za-z0-9_.-]+(?:\[[^\]]*\])?`)

// jobLog reads the end of a job's log, without terminal control codes.
func (f *Forge) jobLog(ctx context.Context, repo forge.Repo, job int64) (string, error) {
	base, err := projectPath(repo)
	if err != nil {
		return "", err
	}
	resp, err := f.send(ctx, request{method: http.MethodGet, path: base + "/jobs/" + strconv.FormatInt(job, 10) + "/trace", raw: true})
	if err != nil {
		return "", err
	}
	text := logControl.ReplaceAllString(string(resp.body), "")
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	return strings.TrimSpace(forge.Keep(text, forge.MaxCheckOutput)), nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
