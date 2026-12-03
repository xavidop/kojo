package forgejo

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// maxEventText bounds the text taken from a status description.
const maxEventText = 4000

// header returns a webhook header under its Forgejo name or, when that is
// not there, its Gitea name: X-Forgejo-Event, X-Gitea-Event.
func header(r *http.Request, name string) string {
	if v := r.Header.Get("X-Forgejo-" + name); v != "" {
		return v
	}
	return r.Header.Get("X-Gitea-" + name)
}

// ParseWebhook verifies the HMAC of a delivery and normalizes it.
//
// It returns forge.ErrBadSignature when the signature is missing or wrong,
// and forge.ErrIgnored for an event or action kōjō does not handle, a
// comment on an issue that does not mention the bot and anything the bot did
// itself. A failed check, a closed pull request and a push are reported
// whoever caused them, except a push by the bot to one of its own kojo/*
// branches.
func (f *Forge) ParseWebhook(r *http.Request, body []byte) (*forge.Event, error) {
	if err := verifySignature(f.secret, header(r, "Signature"), body); err != nil {
		return nil, err
	}
	kind := header(r, "Event")
	if !slices.Contains(handledEvents, kind) {
		return nil, fmt.Errorf("%w: forgejo event %q", forge.ErrIgnored, kind)
	}
	var p hookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("forgejo: decoding the %s payload: %w", kind, err)
	}
	if p.Run != nil {
		// An Actions run names its repository and user itself.
		if p.Repository.FullName == "" {
			p.Repository = p.Run.Repository
		}
		if p.Sender.Login == "" {
			p.Sender = p.Run.TriggerUser
		}
	}
	if p.Repository.FullName == "" {
		return nil, fmt.Errorf("%w: forgejo %s delivery without a repository", forge.ErrIgnored, kind)
	}
	bot, err := f.BotLogin(r.Context())
	if err != nil {
		return nil, fmt.Errorf("forgejo: resolving the bot login: %w", err)
	}

	ev := &forge.Event{
		Repo:       forge.Repo{Forge: Name, Path: p.Repository.FullName},
		Actor:      p.Sender.Login,
		DeliveryID: header(r, "Delivery"),
	}
	byBot := strings.EqualFold(p.Sender.Login, bot)
	ignored := func(why string) (*forge.Event, error) {
		return nil, fmt.Errorf("%w: forgejo %s: %s", forge.ErrIgnored, kind, why)
	}

	switch kind {
	case "issue_comment", "pull_request_comment", "pull_request_approved", "pull_request_rejected":
		if p.Action == "reviewed" && p.Review != nil && p.PullRequest != nil {
			// A submitted review. Forgejo sends its verdict in the event
			// name and in review.type, and only the review's own text:
			// the comments it left on lines of the diff are in no delivery.
			if byBot {
				return ignored("the bot's own review")
			}
			if strings.TrimSpace(p.Review.Content) == "" {
				return ignored("a review without a body")
			}
			ev.Kind = forge.EventPRReview
			if mentions(p.Review.Content, bot) {
				ev.Kind = forge.EventMention
			}
			pr := p.PullRequest
			ev.Number, ev.IsPR, ev.Title, ev.Text, ev.HTMLURL = pr.Number, true, pr.Title, p.Review.Content, pr.HTMLURL
			ev.Ref, ev.SHA = pr.Head.Ref, pr.Head.SHA
			ev.ReviewState = reviewState(kind, p.Review.Type)
			break
		}
		if p.Action != "created" || p.Comment == nil || p.Issue == nil {
			return ignored("action " + p.Action)
		}
		if byBot || strings.EqualFold(p.Comment.User.Login, bot) {
			return ignored("the bot's own comment")
		}
		ev.Number, ev.Title = p.Issue.Number, p.Issue.Title
		ev.IsPR = p.IsPull || present(p.Issue.PullRequest) || kind == "pull_request_comment"
		// A comment that mentions the bot is a request. Any other comment
		// on a pull request is feedback the core may learn from.
		switch {
		case mentions(p.Comment.Body, bot):
			ev.Kind = forge.EventMention
		case !ev.IsPR:
			return ignored("no mention of the bot")
		default:
			ev.Kind = forge.EventPRComment
		}
		ev.Text = p.Comment.Body
		ev.CommentID = strconv.FormatInt(p.Comment.ID, 10)
		ev.HTMLURL = p.Comment.HTMLURL

	case "issues":
		if p.Action != "opened" || p.Issue == nil {
			return ignored("action " + p.Action)
		}
		if byBot {
			return ignored("opened by the bot")
		}
		ev.Kind = forge.EventIssueOpened
		if mentions(p.Issue.Body, bot) {
			ev.Kind = forge.EventMention
		}
		ev.Number, ev.Title, ev.Text, ev.HTMLURL = p.Issue.Number, p.Issue.Title, p.Issue.Body, p.Issue.HTMLURL

	case "pull_request":
		pr := p.PullRequest
		if pr == nil {
			return ignored("no pull request")
		}
		switch {
		case p.Action == "opened" || p.Action == "reopened":
			ev.Kind = forge.EventPROpened
			if p.Action == "opened" && mentions(pr.Body, bot) {
				ev.Kind = forge.EventMention
			}
		case p.Action == "synchronized" || p.Action == "synchronize":
			ev.Kind = forge.EventPRUpdated
		case p.Action == "edited" && p.Changes.Title != nil && wipRE.MatchString(p.Changes.Title.From) && !wipRE.MatchString(pr.Title):
			// The WIP prefix was removed: the pull request is ready.
			ev.Kind = forge.EventPROpened
		case p.Action == "closed":
			// A merge is a "closed" whose pull request says merged. It is
			// reported whoever did it: the fate of a pull request kōjō
			// merged itself counts too.
			ev.Kind, ev.Merged = forge.EventPRClosed, pr.Merged
		default:
			return ignored("action " + p.Action)
		}
		if byBot && ev.Kind != forge.EventPRClosed {
			return ignored("caused by the bot")
		}
		ev.Number, ev.IsPR, ev.Title, ev.Text, ev.HTMLURL = pr.Number, true, pr.Title, pr.Body, pr.HTMLURL
		ev.Ref, ev.SHA = pr.Head.Ref, pr.Head.SHA

	case "push":
		branch, ok := branchOfRef(p.Ref)
		if !ok || strings.Trim(p.After, "0") == "" {
			return ignored("not a push to a branch")
		}
		if ev.Actor == "" {
			ev.Actor = p.Pusher.Login
			byBot = strings.EqualFold(ev.Actor, bot)
		}
		if byBot && strings.HasPrefix(branch, branchPrefix) {
			return ignored("the bot's own push")
		}
		ev.Kind = forge.EventPush
		ev.Ref, ev.SHA, ev.HTMLURL = branch, p.After, p.CompareURL
		if p.TotalCommits <= len(p.Commits) {
			ev.ChangedPaths = changedPaths(p.Commits)
		}

	case "status":
		// A commit status: Gitea 1.24 and later.
		if p.State != "failure" && p.State != "error" {
			return ignored("state " + p.State)
		}
		ev.Kind = forge.EventCheckFailed
		ev.SHA, ev.Title, ev.HTMLURL = p.SHA, p.Context, p.TargetURL
		ev.Text = clip(p.Description, maxEventText)

	case "workflow_run":
		// An Actions run: Gitea 1.25 and later.
		run := p.WorkflowRun
		if p.Action != "completed" || run == nil || run.Conclusion != "failure" {
			return ignored("not a failed run")
		}
		ev.Kind = forge.EventCheckFailed
		ev.Ref, ev.SHA, ev.HTMLURL = run.HeadBranch, run.HeadSHA, run.HTMLURL
		ev.Title = run.DisplayTitle
		if ev.Title == "" {
			ev.Title = run.Name
		}

	case "action_run_failure":
		// An Actions run: Forgejo.
		run := p.Run
		if run == nil {
			return ignored("no run")
		}
		ev.Kind = forge.EventCheckFailed
		ev.SHA, ev.Title, ev.HTMLURL = run.CommitSHA, run.Title, run.HTMLURL
		// prettyref is a branch name, a tag, or "#12" for a pull request.
		if n, err := strconv.Atoi(strings.TrimPrefix(run.PrettyRef, "#")); err == nil && strings.HasPrefix(run.PrettyRef, "#") {
			ev.Number, ev.IsPR = n, true
		} else {
			ev.Ref = run.PrettyRef
		}
	}
	return ev, nil
}

// handledEvents are the X-Forgejo-Event / X-Gitea-Event values ParseWebhook
// decodes.
var handledEvents = []string{
	"issue_comment", "pull_request_comment", "pull_request_approved", "pull_request_rejected",
	"issues", "pull_request", "push",
	"status", "workflow_run", "action_run_failure",
}

// reviewState maps a review's event name and type to a forge verdict. The
// header is pull_request_approved, pull_request_rejected or
// pull_request_comment; review.type is the same with "review_" in it
// (pull_request_review_approved).
func reviewState(event, reviewType string) string {
	switch {
	case event == "pull_request_approved" || strings.HasSuffix(reviewType, "_approved"):
		return forge.ReviewApproved
	case event == "pull_request_rejected" || strings.HasSuffix(reviewType, "_rejected"):
		return forge.ReviewChangesRequested
	}
	return forge.ReviewCommented
}

// verifySignature checks the hex HMAC-SHA256 of body in constant time. An
// empty secret verifies nothing.
func verifySignature(secret []byte, signature string, body []byte) error {
	if len(secret) == 0 {
		return fmt.Errorf("%w: no webhook secret is configured", forge.ErrBadSignature)
	}
	signature = strings.TrimSpace(signature)
	if signature == "" {
		return fmt.Errorf("%w: missing X-Forgejo-Signature", forge.ErrBadSignature)
	}
	got, err := hex.DecodeString(signature)
	if err != nil {
		return fmt.Errorf("%w: malformed signature", forge.ErrBadSignature)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return forge.ErrBadSignature
	}
	return nil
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

type hookRepo struct {
	FullName string `json:"full_name"`
}

type hookCommit struct {
	Added    []string `json:"added"`
	Modified []string `json:"modified"`
	Removed  []string `json:"removed"`
}

// hookPayload is the union of the fields ParseWebhook reads from every
// event it handles.
type hookPayload struct {
	Action     string   `json:"action"`
	Repository hookRepo `json:"repository"`
	Sender     hookUser `json:"sender"`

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
	} `json:"comment"`
	// IsPull marks a comment on a pull request.
	IsPull      bool `json:"is_pull"`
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
	// Review is the verdict and text of a submitted review.
	Review *struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	} `json:"review"`
	Changes struct {
		Title *struct {
			From string `json:"from"`
		} `json:"title"`
	} `json:"changes"`

	// push
	Ref          string       `json:"ref"`
	After        string       `json:"after"`
	CompareURL   string       `json:"compare_url"`
	Commits      []hookCommit `json:"commits"`
	TotalCommits int          `json:"total_commits"`
	Pusher       hookUser     `json:"pusher"`

	// status
	SHA         string `json:"sha"`
	State       string `json:"state"`
	Context     string `json:"context"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`

	// workflow_run
	WorkflowRun *struct {
		Name         string `json:"name"`
		DisplayTitle string `json:"display_title"`
		HeadBranch   string `json:"head_branch"`
		HeadSHA      string `json:"head_sha"`
		Conclusion   string `json:"conclusion"`
		HTMLURL      string `json:"html_url"`
	} `json:"workflow_run"`

	// action_run_failure
	Run *struct {
		Title       string   `json:"title"`
		PrettyRef   string   `json:"prettyref"`
		CommitSHA   string   `json:"commit_sha"`
		HTMLURL     string   `json:"html_url"`
		Repository  hookRepo `json:"repository"`
		TriggerUser hookUser `json:"trigger_user"`
	} `json:"run"`
}
