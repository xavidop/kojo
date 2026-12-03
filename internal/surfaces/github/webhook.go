package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const (
	signatureHeader = "X-Hub-Signature-256"
	eventHeader     = "X-GitHub-Event"
	deliveryHeader  = "X-GitHub-Delivery"
	// maxPushCommits is how many commits GitHub puts in a push payload.
	maxPushCommits = 2048
	// maxEventText bounds the text taken from a check's output.
	maxEventText = 4000
)

// ParseWebhook verifies the HMAC of a delivery and normalizes it.
//
// It returns forge.ErrBadSignature when the signature is missing or wrong,
// and forge.ErrIgnored for a ping, an event or action kōjō does not handle,
// a comment on an issue that does not mention the bot and anything the bot
// did itself. A failed check, a closed pull request and a push are reported
// whoever caused them, except a push by the bot to one of its own kojo/*
// branches.
func (f *Forge) ParseWebhook(r *http.Request, body []byte) (*forge.Event, error) {
	if err := verifySignature(f.secret, r.Header.Get(signatureHeader), body); err != nil {
		return nil, err
	}
	kind := r.Header.Get(eventHeader)
	if !slices.Contains(handledEvents, kind) {
		return nil, fmt.Errorf("%w: github event %q", forge.ErrIgnored, kind)
	}

	// A webhook configured for form encoding wraps the JSON in "payload".
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "application/x-www-form-urlencoded" {
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, fmt.Errorf("github: decoding the %s form payload: %w", kind, err)
		}
		body = []byte(form.Get("payload"))
	}
	var p hookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("github: decoding the %s payload: %w", kind, err)
	}
	if p.Repository.FullName == "" {
		return nil, fmt.Errorf("%w: github %s delivery without a repository", forge.ErrIgnored, kind)
	}
	slug, err := f.appSlug(r.Context())
	if err != nil {
		return nil, fmt.Errorf("github: resolving the bot login: %w", err)
	}

	ev := &forge.Event{
		Repo:       forge.Repo{Forge: Name, Path: p.Repository.FullName},
		Actor:      p.Sender.Login,
		DeliveryID: r.Header.Get(deliveryHeader),
	}
	byBot := strings.EqualFold(p.Sender.Login, slug+"[bot]")
	ignored := func(why string) (*forge.Event, error) {
		return nil, fmt.Errorf("%w: github %s: %s", forge.ErrIgnored, kind, why)
	}

	switch kind {
	case "issue_comment", "pull_request_review_comment":
		if p.Action != "created" || p.Comment == nil {
			return ignored("action " + p.Action)
		}
		if byBot || strings.EqualFold(p.Comment.User.Login, slug+"[bot]") {
			return ignored("the bot's own comment")
		}
		switch {
		case p.Issue != nil:
			ev.Number, ev.Title, ev.IsPR = p.Issue.Number, p.Issue.Title, present(p.Issue.PullRequest)
		case p.PullRequest != nil:
			ev.Number, ev.Title, ev.IsPR = p.PullRequest.Number, p.PullRequest.Title, true
			ev.Ref, ev.SHA = p.PullRequest.Head.Ref, p.PullRequest.Head.SHA
		default:
			return ignored("comment without an issue or pull request")
		}
		// A comment that mentions the bot is a request. Any other comment
		// on a pull request is feedback the core may learn from; on an
		// issue it is nothing to kōjō.
		switch {
		case mentions(p.Comment.Body, slug):
			ev.Kind = forge.EventMention
		case !ev.IsPR:
			return ignored("no mention of the bot")
		case kind == "pull_request_review_comment":
			ev.Kind = forge.EventPRReviewComment
			ev.Path, ev.DiffHunk = p.Comment.Path, clip(p.Comment.DiffHunk, maxEventText)
			// line is null for a comment on a line the diff no longer has.
			ev.Line = p.Comment.Line
			if ev.Line == 0 {
				ev.Line = p.Comment.OriginalLine
			}
		default:
			ev.Kind = forge.EventPRComment
		}
		ev.Text = p.Comment.Body
		ev.CommentID = fmt.Sprint(p.Comment.ID)
		ev.HTMLURL = p.Comment.HTMLURL

	case "pull_request_review":
		// A review is submitted once; its inline comments arrive on their
		// own as pull_request_review_comment. A review without a body (the
		// wrapper GitHub makes around a single comment, a bare approval)
		// says nothing.
		if p.Action != "submitted" || p.Review == nil || p.PullRequest == nil {
			return ignored("action " + p.Action)
		}
		if byBot || strings.EqualFold(p.Review.User.Login, slug+"[bot]") {
			return ignored("the bot's own review")
		}
		if strings.TrimSpace(p.Review.Body) == "" {
			return ignored("a review without a body")
		}
		ev.Kind = forge.EventPRReview
		if mentions(p.Review.Body, slug) {
			ev.Kind = forge.EventMention
		}
		pr := p.PullRequest
		ev.Number, ev.IsPR, ev.Title, ev.Text = pr.Number, true, pr.Title, p.Review.Body
		ev.Ref, ev.SHA = pr.Head.Ref, pr.Head.SHA
		ev.ReviewState = strings.ToLower(p.Review.State)
		ev.CommentID = fmt.Sprint(p.Review.ID)
		ev.HTMLURL = p.Review.HTMLURL

	case "issues":
		if p.Action != "opened" || p.Issue == nil {
			return ignored("action " + p.Action)
		}
		if byBot {
			return ignored("opened by the bot")
		}
		ev.Kind = forge.EventIssueOpened
		if mentions(p.Issue.Body, slug) {
			ev.Kind = forge.EventMention
		}
		ev.Number, ev.Title, ev.Text, ev.HTMLURL = p.Issue.Number, p.Issue.Title, p.Issue.Body, p.Issue.HTMLURL

	case "pull_request":
		if p.PullRequest == nil {
			return ignored("no pull request")
		}
		switch p.Action {
		case "opened", "reopened", "ready_for_review":
			ev.Kind = forge.EventPROpened
			if p.Action == "opened" && mentions(p.PullRequest.Body, slug) {
				ev.Kind = forge.EventMention
			}
		case "synchronize":
			ev.Kind = forge.EventPRUpdated
		case "closed":
			// Reported whoever closed it: the fate of a pull request kōjō
			// merged itself counts too.
			ev.Kind, ev.Merged = forge.EventPRClosed, p.PullRequest.Merged
		default:
			return ignored("action " + p.Action)
		}
		if byBot && ev.Kind != forge.EventPRClosed {
			return ignored("caused by the bot")
		}
		pr := p.PullRequest
		ev.Number, ev.IsPR, ev.Title, ev.Text, ev.HTMLURL = pr.Number, true, pr.Title, pr.Body, pr.HTMLURL
		ev.Ref, ev.SHA = pr.Head.Ref, pr.Head.SHA

	case "check_run":
		c := p.CheckRun
		if p.Action != "completed" || c == nil || !failedConclusion(c.Conclusion) {
			return ignored("not a failed check")
		}
		if strings.EqualFold(c.App.Slug, slug) {
			return ignored("the bot's own check")
		}
		ev.Kind = forge.EventCheckFailed
		ev.Title, ev.SHA, ev.Ref, ev.HTMLURL = c.Name, c.HeadSHA, c.CheckSuite.HeadBranch, c.HTMLURL
		ev.Text = clip(strings.TrimSpace(c.Output.Title+"\n\n"+c.Output.Summary), maxEventText)
		if len(c.PullRequests) > 0 {
			ev.Number, ev.IsPR = c.PullRequests[0].Number, true
		}

	case "check_suite":
		s := p.CheckSuite
		if p.Action != "completed" || s == nil || !failedConclusion(s.Conclusion) {
			return ignored("not a failed check suite")
		}
		if strings.EqualFold(s.App.Slug, slug) {
			return ignored("the bot's own check suite")
		}
		ev.Kind = forge.EventCheckFailed
		ev.Title, ev.SHA, ev.Ref = s.App.Name, s.HeadSHA, s.HeadBranch
		if len(s.PullRequests) > 0 {
			ev.Number, ev.IsPR = s.PullRequests[0].Number, true
		}

	case "push":
		branch, ok := branchOfRef(p.Ref)
		if !ok || p.Deleted {
			return ignored("not a push to a branch")
		}
		if byBot && strings.HasPrefix(branch, branchPrefix) {
			return ignored("the bot's own push")
		}
		ev.Kind = forge.EventPush
		ev.Ref, ev.SHA, ev.HTMLURL = branch, p.After, p.Compare
		if ev.Actor == "" {
			ev.Actor = p.Pusher.Name
		}
		if len(p.Commits) < maxPushCommits {
			ev.ChangedPaths = changedPaths(p.Commits)
		}
	}
	return ev, nil
}

// handledEvents are the X-GitHub-Event values ParseWebhook decodes. They
// are also the events the App manifest subscribes to.
var handledEvents = []string{
	"issue_comment", "pull_request_review_comment", "pull_request_review", "issues", "pull_request",
	"check_run", "check_suite", "push",
}

// verifySignature checks "sha256=<hex HMAC-SHA256 of body>" in constant
// time. An empty secret verifies nothing.
func verifySignature(secret []byte, header string, body []byte) error {
	if len(secret) == 0 {
		return fmt.Errorf("%w: no webhook secret is configured", forge.ErrBadSignature)
	}
	sum, ok := strings.CutPrefix(strings.TrimSpace(header), "sha256=")
	if !ok {
		return fmt.Errorf("%w: missing %s", forge.ErrBadSignature, signatureHeader)
	}
	got, err := hex.DecodeString(sum)
	if err != nil {
		return fmt.Errorf("%w: malformed %s", forge.ErrBadSignature, signatureHeader)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return forge.ErrBadSignature
	}
	return nil
}

// failedConclusion reports whether a completed check is worth a
// check_failed event. A cancelled or skipped check is not.
func failedConclusion(conclusion string) bool {
	return conclusion == "failure" || conclusion == "timed_out" || conclusion == "startup_failure"
}

// changedPaths is the sorted set of files the commits of a push touched.
func changedPaths(commits []hookCommit) []string {
	var paths []string
	for _, c := range commits {
		paths = append(paths, c.Added...)
		paths = append(paths, c.Modified...)
		paths = append(paths, c.Removed...)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

type hookUser struct {
	Login string `json:"login"`
}

type hookCommit struct {
	Added    []string `json:"added"`
	Modified []string `json:"modified"`
	Removed  []string `json:"removed"`
}

type hookPRRef struct {
	Number int `json:"number"`
}

// hookPayload is the union of the fields ParseWebhook reads from every
// event it handles.
type hookPayload struct {
	Action     string `json:"action"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Sender hookUser `json:"sender"`

	Issue *struct {
		Number      int             `json:"number"`
		Title       string          `json:"title"`
		Body        string          `json:"body"`
		HTMLURL     string          `json:"html_url"`
		PullRequest json.RawMessage `json:"pull_request"`
	} `json:"issue"`
	Comment *struct {
		ID      int64    `json:"id"`
		Body    string   `json:"body"`
		HTMLURL string   `json:"html_url"`
		User    hookUser `json:"user"`
		// pull_request_review_comment
		Path         string `json:"path"`
		DiffHunk     string `json:"diff_hunk"`
		Line         int    `json:"line"`
		OriginalLine int    `json:"original_line"`
	} `json:"comment"`
	Review *struct {
		ID      int64    `json:"id"`
		Body    string   `json:"body"`
		State   string   `json:"state"`
		HTMLURL string   `json:"html_url"`
		User    hookUser `json:"user"`
	} `json:"review"`
	PullRequest *struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Merged  bool   `json:"merged"`
		Head    struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
	} `json:"pull_request"`
	CheckRun *struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Conclusion string `json:"conclusion"`
		HTMLURL    string `json:"html_url"`
		Output     struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"output"`
		CheckSuite struct {
			HeadBranch string `json:"head_branch"`
		} `json:"check_suite"`
		App struct {
			Slug string `json:"slug"`
		} `json:"app"`
		PullRequests []hookPRRef `json:"pull_requests"`
	} `json:"check_run"`
	CheckSuite *struct {
		HeadBranch string `json:"head_branch"`
		HeadSHA    string `json:"head_sha"`
		Conclusion string `json:"conclusion"`
		App        struct {
			Slug string `json:"slug"`
			Name string `json:"name"`
		} `json:"app"`
		PullRequests []hookPRRef `json:"pull_requests"`
	} `json:"check_suite"`

	// push
	Ref     string       `json:"ref"`
	After   string       `json:"after"`
	Compare string       `json:"compare"`
	Deleted bool         `json:"deleted"`
	Commits []hookCommit `json:"commits"`
	Pusher  struct {
		Name string `json:"name"`
	} `json:"pusher"`
}
