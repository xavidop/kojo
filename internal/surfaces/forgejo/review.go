package forgejo

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// apiPRReview is one entry of GET /pulls/{n}/reviews.
type apiPRReview struct {
	ID            int64     `json:"id"`
	User          apiUser   `json:"user"`
	Body          string    `json:"body"`
	State         string    `json:"state"`
	Dismissed     bool      `json:"dismissed"`
	Stale         bool      `json:"stale"`
	CommentsCount int       `json:"comments_count"`
	HTMLURL       string    `json:"html_url"`
	SubmittedAt   time.Time `json:"submitted_at"`
}

// apiPRReviewComment is one entry of GET /pulls/{n}/reviews/{id}/comments.
// position is the line in the new version of the file; original_position
// the line in the old one, for a comment on a removed line.
type apiPRReviewComment struct {
	ID               int64     `json:"id"`
	User             apiUser   `json:"user"`
	Body             string    `json:"body"`
	Path             string    `json:"path"`
	Position         int       `json:"position"`
	OriginalPosition int       `json:"original_position"`
	DiffHunk         string    `json:"diff_hunk"`
	HTMLURL          string    `json:"html_url"`
	CreatedAt        time.Time `json:"created_at"`
}

// prReviewStates maps the states of a submitted review to forge verdicts. A
// pending review is a draft only its author sees, and a review request is
// not a review: neither is listed.
var prReviewStates = map[string]string{
	"APPROVED":        forge.ReviewApproved,
	"REQUEST_CHANGES": forge.ReviewChangesRequested,
	"COMMENT":         forge.ReviewCommented,
}

// maxReviews bounds the reviews whose line comments ListReviewComments
// reads, one request each: the most recent ones.
const maxReviews = 50

// ListReviewComments lists the review of a pull request, oldest first: the
// text of each submitted review and the comments on lines of its diff,
// which the forge files under the review they were submitted with. A
// dismissed review is left out with its comments; the comments of a review
// made on an earlier version of the diff (stale) are marked outdated.
func (f *Forge) ListReviewComments(ctx context.Context, repo forge.Repo, number int) ([]forge.ReviewComment, error) {
	base := "/pulls/" + strconv.Itoa(number) + "/reviews"
	reviews, err := repoListWhere(ctx, f, repo, request{method: http.MethodGet, path: base}, 0, func(r apiPRReview) bool {
		_, ok := prReviewStates[r.State]
		return ok && !r.Dismissed
	})
	if err != nil {
		return nil, err
	}
	if len(reviews) > maxReviews {
		reviews = reviews[len(reviews)-maxReviews:]
	}
	var out []forge.ReviewComment
	for _, r := range reviews {
		if strings.TrimSpace(r.Body) != "" {
			out = append(out, forge.ReviewComment{ID: "review-" + strconv.FormatInt(r.ID, 10), Author: r.User.Login, Body: r.Body,
				State: prReviewStates[r.State], HTMLURL: r.HTMLURL, CreatedAt: r.SubmittedAt})
		}
		if r.CommentsCount == 0 {
			continue
		}
		var comments []apiPRReviewComment
		rq := request{method: http.MethodGet, path: base + "/" + strconv.FormatInt(r.ID, 10) + "/comments"}
		if err := f.repoCall(ctx, repo, rq, &comments); err != nil {
			return nil, err
		}
		for _, c := range comments {
			line := c.Position
			if line == 0 {
				line = c.OriginalPosition
			}
			out = append(out, forge.ReviewComment{ID: strconv.FormatInt(c.ID, 10), Author: c.User.Login, Body: c.Body, Path: c.Path,
				Line: line, DiffHunk: c.DiffHunk, Outdated: r.Stale, HTMLURL: c.HTMLURL, CreatedAt: c.CreatedAt})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	if len(out) > forge.MaxReviewComments {
		out = out[len(out)-forge.MaxReviewComments:]
	}
	return out, nil
}

// CheckRuns lists the commit statuses of a commit, the jobs of Forgejo and
// Gitea Actions among them, each with its description: the forge keeps no
// other output a token can read. A warning counts as success, as it does
// for ChecksStatus.
func (f *Forge) CheckRuns(ctx context.Context, repo forge.Repo, sha string) ([]forge.CheckRun, error) {
	var combined struct {
		Statuses []struct {
			Context     string `json:"context"`
			Status      string `json:"status"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		} `json:"statuses"`
	}
	rq := request{method: http.MethodGet, path: "/commits/" + url.PathEscape(sha) + "/status"}
	if err := f.repoCall(ctx, repo, rq, &combined); err != nil {
		return nil, err
	}
	out := make([]forge.CheckRun, 0, len(combined.Statuses))
	for _, s := range combined.Statuses {
		state := forge.ChecksPending
		switch s.Status {
		case "success", "warning":
			state = forge.ChecksSuccess
		case "failure", "error":
			state = forge.ChecksFailure
		}
		out = append(out, forge.CheckRun{Name: s.Context, State: state, URL: s.TargetURL,
			Output: forge.Keep(strings.TrimSpace(s.Description), forge.MaxCheckOutput)})
	}
	return out, nil
}
