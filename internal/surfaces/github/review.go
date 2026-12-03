package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// apiReviewComment is one entry of GET /pulls/{n}/comments: a comment on a
// line of the diff. line is null once a push moved the line out of the
// diff; original_line is where it was.
type apiReviewComment struct {
	ID           int64     `json:"id"`
	User         apiUser   `json:"user"`
	Body         string    `json:"body"`
	Path         string    `json:"path"`
	Line         *int      `json:"line"`
	OriginalLine *int      `json:"original_line"`
	DiffHunk     string    `json:"diff_hunk"`
	HTMLURL      string    `json:"html_url"`
	CreatedAt    time.Time `json:"created_at"`
}

// apiReview is one entry of GET /pulls/{n}/reviews.
type apiReview struct {
	ID          int64     `json:"id"`
	User        apiUser   `json:"user"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// reviewStates maps the states of a submitted review to forge verdicts. A
// pending review is a draft only its author sees, and a dismissed one was
// set aside by a maintainer: neither is listed.
var reviewStates = map[string]string{
	"APPROVED":          forge.ReviewApproved,
	"CHANGES_REQUESTED": forge.ReviewChangesRequested,
	"COMMENTED":         forge.ReviewCommented,
}

// ListReviewComments lists the review of a pull request, oldest first: the
// comments on lines of its diff (GET /pulls/{n}/comments) and the text of
// each submitted review (GET /pulls/{n}/reviews). A review without text is
// left out; its comments on lines are listed on their own.
func (f *Forge) ListReviewComments(ctx context.Context, repo forge.Repo, number int) ([]forge.ReviewComment, error) {
	base := "/pulls/" + strconv.Itoa(number)
	lines, err := repoList(ctx, f, repo, request{method: http.MethodGet, path: base + "/comments"}, 0,
		func(body []byte) ([]forge.ReviewComment, error) {
			page, err := array[apiReviewComment](body)
			if err != nil {
				return nil, err
			}
			out := make([]forge.ReviewComment, 0, len(page))
			for _, c := range page {
				rc := forge.ReviewComment{ID: strconv.FormatInt(c.ID, 10), Author: c.User.Login, Body: c.Body, Path: c.Path,
					DiffHunk: c.DiffHunk, HTMLURL: c.HTMLURL, CreatedAt: c.CreatedAt, Outdated: c.Line == nil}
				switch {
				case c.Line != nil:
					rc.Line = *c.Line
				case c.OriginalLine != nil:
					rc.Line = *c.OriginalLine
				}
				out = append(out, rc)
			}
			return out, nil
		})
	if err != nil {
		return nil, err
	}
	reviews, err := repoList(ctx, f, repo, request{method: http.MethodGet, path: base + "/reviews"}, 0,
		func(body []byte) ([]forge.ReviewComment, error) {
			page, err := array[apiReview](body)
			if err != nil {
				return nil, err
			}
			out := make([]forge.ReviewComment, 0, len(page))
			for _, r := range page {
				state, ok := reviewStates[r.State]
				if !ok || strings.TrimSpace(r.Body) == "" {
					continue
				}
				out = append(out, forge.ReviewComment{ID: "review-" + strconv.FormatInt(r.ID, 10), Author: r.User.Login, Body: r.Body,
					State: state, HTMLURL: r.HTMLURL, CreatedAt: r.SubmittedAt})
			}
			return out, nil
		})
	if err != nil {
		return nil, err
	}
	return newestReview(append(lines, reviews...)), nil
}

// newestReview sorts a review oldest first and keeps the newest
// forge.MaxReviewComments of it.
func newestReview(all []forge.ReviewComment) []forge.ReviewComment {
	sort.SliceStable(all, func(i, j int) bool { return all[i].CreatedAt.Before(all[j].CreatedAt) })
	if len(all) > forge.MaxReviewComments {
		all = all[len(all)-forge.MaxReviewComments:]
	}
	return all
}

// apiCheckRun is one entry of GET /commits/{sha}/check-runs.
type apiCheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	DetailsURL string `json:"details_url"`
	Output     struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
		Text    string `json:"text"`
	} `json:"output"`
}

// apiStatus is one entry of the statuses of GET /commits/{sha}/status.
type apiStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
}

// CheckRuns lists the check runs of a commit, then its commit statuses,
// each with the output GitHub keeps for it: a check run's title, summary
// and text, a status's description. The states are read as ChecksStatus
// reads them.
func (f *Forge) CheckRuns(ctx context.Context, repo forge.Repo, sha string) ([]forge.CheckRun, error) {
	base := "/commits/" + url.PathEscape(sha)
	out, err := repoList(ctx, f, repo, request{method: http.MethodGet, path: base + "/check-runs"}, 0,
		func(body []byte) ([]forge.CheckRun, error) {
			var page struct {
				CheckRuns []apiCheckRun `json:"check_runs"`
			}
			if err := json.Unmarshal(body, &page); err != nil {
				return nil, err
			}
			runs := make([]forge.CheckRun, 0, len(page.CheckRuns))
			for _, c := range page.CheckRuns {
				state := forge.ChecksFailure
				switch {
				case c.Status != "completed":
					state = forge.ChecksPending
				case c.Conclusion == "success" || c.Conclusion == "neutral" || c.Conclusion == "skipped":
					state = forge.ChecksSuccess
				}
				var text []string
				for _, s := range []string{c.Output.Title, c.Output.Summary, c.Output.Text} {
					if s = strings.TrimSpace(s); s != "" {
						text = append(text, s)
					}
				}
				runs = append(runs, forge.CheckRun{Name: c.Name, State: state, URL: firstNonEmpty(c.HTMLURL, c.DetailsURL),
					Output: forge.Keep(strings.Join(text, "\n\n"), forge.MaxCheckOutput)})
			}
			return runs, nil
		})
	if err != nil {
		return nil, err
	}
	var combined struct {
		Statuses []apiStatus `json:"statuses"`
	}
	err = f.repoCall(ctx, repo, request{method: http.MethodGet, path: base + "/status"}, &combined)
	switch {
	case err == nil:
		for _, s := range combined.Statuses {
			state := forge.ChecksFailure
			switch s.State {
			case "success":
				state = forge.ChecksSuccess
			case "pending":
				state = forge.ChecksPending
			}
			out = append(out, forge.CheckRun{Name: s.Context, State: state, URL: s.TargetURL,
				Output: forge.Keep(strings.TrimSpace(s.Description), forge.MaxCheckOutput)})
		}
	case errors.Is(err, forge.ErrUnauthorized):
		// An App created before kōjō asked for statuses:read, as in
		// ChecksStatus.
		f.log.WarnContext(ctx, "github: cannot read commit statuses", "repo", repo.Path, "err", err)
	default:
		return nil, err
	}
	return out, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
