package bitbucket

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// maxEventText bounds the text taken from a status description.
const maxEventText = 4000

// handledEvents are the X-Event-Key values ParseWebhook decodes.
var handledEvents = []string{
	"pullrequest:comment_created", "pullrequest:created", "pullrequest:push",
	"pullrequest:fulfilled", "pullrequest:rejected",
	"repo:push", "repo:commit_status_created", "repo:commit_status_updated",
}

// ParseWebhook verifies the HMAC of a delivery and normalizes it.
//
// It returns forge.ErrBadSignature when the signature is missing or wrong,
// and forge.ErrIgnored for an event kōjō does not handle (issue events
// among them: Bitbucket Cloud has no issues any more), and anything the bot
// did itself. A failed build, a merged or declined pull request and a push
// are reported whoever caused them, except a push by the bot to one of its
// own kojo/* branches.
//
// Bitbucket sends a pull request's commits abbreviated, so events about a
// pull request carry no SHA.
func (f *Forge) ParseWebhook(r *http.Request, body []byte) (*forge.Event, error) {
	if err := verifySignature(f.secret, r.Header.Get("X-Hub-Signature"), body); err != nil {
		return nil, err
	}
	kind := r.Header.Get("X-Event-Key")
	if !slices.Contains(handledEvents, kind) {
		return nil, fmt.Errorf("%w: bitbucket event %q", forge.ErrIgnored, kind)
	}
	var p hookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("bitbucket: decoding the %s payload: %w", kind, err)
	}
	if p.Repository.FullName == "" {
		return nil, fmt.Errorf("%w: bitbucket %s delivery without a repository", forge.ErrIgnored, kind)
	}
	bot, err := f.account(r.Context())
	if err != nil {
		return nil, fmt.Errorf("bitbucket: resolving the bot account: %w", err)
	}

	ev := &forge.Event{
		Repo:       forge.Repo{Forge: Name, Path: p.Repository.FullName},
		Actor:      p.Actor.login(),
		DeliveryID: r.Header.Get("X-Request-UUID"),
	}
	byBot := p.Actor.same(bot)
	ignored := func(why string) (*forge.Event, error) {
		return nil, fmt.Errorf("%w: bitbucket %s: %s", forge.ErrIgnored, kind, why)
	}
	pr := p.PullRequest
	fromPR := func() {
		ev.Number, ev.IsPR, ev.Title, ev.HTMLURL = pr.ID, true, pr.Title, pr.Links.HTML.Href
		ev.Ref = pr.Source.Branch.Name
	}

	switch kind {
	case "pullrequest:comment_created":
		c := p.Comment
		if pr == nil || c == nil {
			return ignored("no pull request or comment")
		}
		if byBot || c.User.same(bot) {
			return ignored("the bot's own comment")
		}
		if c.Deleted || c.Pending {
			return ignored("a deleted or unpublished comment")
		}
		fromPR()
		// A comment that mentions the bot is a request. Any other comment
		// is feedback the core may learn from: on a line of the diff, or
		// on the conversation.
		switch {
		case mentions(c.Content.Raw, bot):
			ev.Kind = forge.EventMention
		case c.Inline != nil:
			ev.Kind = forge.EventPRReviewComment
			ev.Path, ev.Line = c.Inline.Path, c.line()
		default:
			ev.Kind = forge.EventPRComment
		}
		ev.Text, ev.CommentID = c.Content.Raw, fmt.Sprint(c.ID)
		if c.Links.HTML.Href != "" {
			ev.HTMLURL = c.Links.HTML.Href
		}

	case "pullrequest:created", "pullrequest:push":
		if pr == nil {
			return ignored("no pull request")
		}
		if byBot {
			return ignored("caused by the bot")
		}
		fromPR()
		ev.Text = pr.body()
		switch {
		case kind == "pullrequest:push":
			ev.Kind = forge.EventPRUpdated
		case mentions(pr.body(), bot):
			ev.Kind = forge.EventMention
		default:
			ev.Kind = forge.EventPROpened
		}

	case "pullrequest:fulfilled", "pullrequest:rejected":
		// Reported whoever did it: the fate of a pull request kōjō merged
		// itself counts too.
		if pr == nil {
			return ignored("no pull request")
		}
		fromPR()
		ev.Kind, ev.Merged = forge.EventPRClosed, kind == "pullrequest:fulfilled"

	case "repo:push":
		change := f.pushedBranch(r, ev.Repo, p.Push)
		if change == nil {
			return ignored("not a push to a branch")
		}
		if byBot && strings.HasPrefix(change.New.Name, branchPrefix) {
			return ignored("the bot's own push")
		}
		ev.Kind = forge.EventPush
		ev.Ref, ev.SHA, ev.HTMLURL = change.New.Name, change.New.Target.Hash, change.Links.HTML.Href
		// The payload names no files: ChangedPaths stays nil, unknown.

	case "repo:commit_status_created", "repo:commit_status_updated":
		s := p.CommitStatus
		if s == nil || s.State != "FAILED" {
			return ignored("not a failed build")
		}
		ev.Kind = forge.EventCheckFailed
		ev.SHA = s.commit()
		ev.Ref, ev.HTMLURL = s.Refname, s.URL
		ev.Title = s.Name
		if ev.Title == "" {
			ev.Title = s.Key
		}
		ev.Text = clip(s.Description, maxEventText)
	}
	return ev, nil
}

// pushedBranch is the branch change of a push that the event reports: the
// only one, or, when a push moved several branches, the one of the main
// branch if it is among them, else the first. Deleted branches and tags do
// not count.
func (f *Forge) pushedBranch(r *http.Request, repo forge.Repo, push *hookPush) *hookChange {
	if push == nil {
		return nil
	}
	var branches []*hookChange
	for i := range push.Changes {
		c := &push.Changes[i]
		if c.New != nil && c.New.Type == "branch" && c.New.Name != "" && strings.Trim(c.New.Target.Hash, "0") != "" {
			branches = append(branches, c)
		}
	}
	switch len(branches) {
	case 0:
		return nil
	case 1:
		return branches[0]
	}
	if info, err := f.getRepo(r.Context(), repo); err == nil && info.MainBranch != nil {
		for _, c := range branches {
			if c.New.Name == info.MainBranch.Name {
				return c
			}
		}
	}
	return branches[0]
}

// verifySignature checks X-Hub-Signature, "sha256=" and the hex HMAC-SHA256
// of body, in constant time. Bitbucket names the hash in the header (as
// WebSub does) and sends sha256; any other is refused. An empty secret
// verifies nothing.
func verifySignature(secret []byte, header string, body []byte) error {
	if len(secret) == 0 {
		return fmt.Errorf("%w: no webhook secret is configured", forge.ErrBadSignature)
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return fmt.Errorf("%w: missing X-Hub-Signature", forge.ErrBadSignature)
	}
	method, signature, ok := strings.Cut(header, "=")
	if !ok || !strings.EqualFold(method, "sha256") {
		return fmt.Errorf("%w: X-Hub-Signature is not a sha256 signature", forge.ErrBadSignature)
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

type hookRef struct {
	Type   string `json:"type"` // branch, tag
	Name   string `json:"name"`
	Target struct {
		Hash string `json:"hash"`
	} `json:"target"`
}

type hookChange struct {
	// New is null for a deleted branch.
	New   *hookRef `json:"new"`
	Links struct {
		HTML apiLink `json:"html"`
	} `json:"links"`
}

type hookPush struct {
	Changes []hookChange `json:"changes"`
}

type hookStatus struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	State       string `json:"state"` // INPROGRESS, SUCCESSFUL, FAILED, STOPPED
	Description string `json:"description"`
	URL         string `json:"url"`
	// Refname is the branch that pointed at the commit when the status
	// was created.
	Refname string `json:"refname"`
	Commit  *struct {
		Hash string `json:"hash"`
	} `json:"commit"`
	Links struct {
		Commit apiLink `json:"commit"`
	} `json:"links"`
}

// commit is the full hash of the commit a status is about: its commit
// field where the payload has one, else the end of its commit link (the
// documented example has only the link).
func (s hookStatus) commit() string {
	if s.Commit != nil && fullSHA.MatchString(s.Commit.Hash) {
		return s.Commit.Hash
	}
	if last := path.Base(strings.TrimRight(s.Links.Commit.Href, "/")); fullSHA.MatchString(last) {
		return last
	}
	return ""
}

// hookPayload is the union of the fields ParseWebhook reads from every
// event it handles.
type hookPayload struct {
	Actor      apiAccount `json:"actor"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	PullRequest  *apiPR      `json:"pullrequest"`
	Comment      *apiComment `json:"comment"`
	Push         *hookPush   `json:"push"`
	CommitStatus *hookStatus `json:"commit_status"`
}
