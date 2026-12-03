package gitlab

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const (
	tokenHeader = "X-Gitlab-Token"
	eventHeader = "X-Gitlab-Event"
	// GitLab 17.4 added Idempotency-Key, which stays the same when a
	// delivery is retried. X-Gitlab-Event-UUID is there since 15.x.
	idempotencyHeader = "Idempotency-Key"
	eventUUIDHeader   = "X-Gitlab-Event-UUID"
)

// ParseWebhook checks the secret token of a delivery and normalizes it.
//
// It returns forge.ErrBadSignature when X-Gitlab-Token is missing or wrong,
// and forge.ErrIgnored for an event or action kōjō does not handle, a
// comment on an issue that does not mention the bot and anything the bot did
// itself. A failed pipeline, a merged or closed merge request and a push are
// reported whoever caused them, except a push by the bot to one of its own
// kojo/* branches.
//
// The confidential variants of the issue and note hooks are handled like
// the public ones (GitLab only sends them to a webhook that asked for them),
// and the event is marked Confidential.
func (f *Forge) ParseWebhook(r *http.Request, body []byte) (*forge.Event, error) {
	if err := verifyToken(f.secret, r.Header.Get(tokenHeader)); err != nil {
		return nil, err
	}
	hook := r.Header.Get(eventHeader)
	if !slices.Contains(handledHooks, hook) {
		return nil, fmt.Errorf("%w: gitlab %q", forge.ErrIgnored, hook)
	}
	var p hookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("gitlab: decoding the %s payload: %w", hook, err)
	}
	if p.Project.PathWithNamespace == "" {
		return nil, fmt.Errorf("%w: gitlab %s without a project", forge.ErrIgnored, hook)
	}
	bot, err := f.BotLogin(r.Context())
	if err != nil {
		return nil, fmt.Errorf("gitlab: resolving the bot login: %w", err)
	}

	actor := p.User.Username
	if actor == "" {
		actor = p.UserUsername
	}
	ev := &forge.Event{
		Repo:       forge.Repo{Forge: Name, Path: p.Project.PathWithNamespace},
		Actor:      actor,
		DeliveryID: r.Header.Get(idempotencyHeader),
		// A confidential issue, or an internal note, is only for the
		// project's members even on a public project.
		Confidential: strings.HasPrefix(hook, "Confidential "),
	}
	if ev.DeliveryID == "" {
		ev.DeliveryID = r.Header.Get(eventUUIDHeader)
	}
	byBot := strings.EqualFold(actor, bot)
	ignored := func(why string) (*forge.Event, error) {
		return nil, fmt.Errorf("%w: gitlab %s: %s", forge.ErrIgnored, hook, why)
	}
	attr := p.ObjectAttributes

	switch hook {
	case "Note Hook", "Confidential Note Hook":
		if attr.System || (attr.Action != "" && attr.Action != "create") {
			return ignored("not a new comment")
		}
		if byBot {
			return ignored("the bot's own comment")
		}
		switch {
		case attr.NoteableType == "Issue" && p.Issue != nil:
			ev.Number, ev.Title = p.Issue.IID, p.Issue.Title
		case attr.NoteableType == "MergeRequest" && p.MergeRequest != nil:
			mr := p.MergeRequest
			ev.Number, ev.Title, ev.IsPR = mr.IID, mr.Title, true
			ev.Ref, ev.SHA = mr.SourceBranch, mr.LastCommit.ID
		default:
			return ignored("comment on a " + attr.NoteableType)
		}
		// A comment that mentions the bot is a request. Any other comment
		// on a merge request is feedback the core may learn from: GitLab
		// has no review body, so a review's summary and its comments on
		// the diff all arrive here, one note each.
		switch {
		case mentions(attr.Note, bot):
			ev.Kind = forge.EventMention
		case !ev.IsPR:
			return ignored("no mention of the bot")
		default:
			ev.Kind = forge.EventPRComment
			if pos := attr.position(); pos != nil {
				ev.Kind = forge.EventPRReviewComment
				ev.Path, ev.Line = pos.NewPath, pos.NewLine
				if ev.Path == "" {
					ev.Path = pos.OldPath
				}
				if ev.Line == 0 {
					ev.Line = pos.OldLine
				}
			}
		}
		ev.Text = attr.Note
		ev.CommentID = strconv.FormatInt(attr.ID, 10)
		ev.HTMLURL = attr.URL

	case "Issue Hook", "Confidential Issue Hook":
		if attr.Action != "open" {
			return ignored("action " + attr.Action)
		}
		if byBot {
			return ignored("opened by the bot")
		}
		ev.Kind = forge.EventIssueOpened
		if mentions(attr.Description, bot) {
			ev.Kind = forge.EventMention
		}
		ev.Number, ev.Title, ev.Text, ev.HTMLURL = attr.IID, attr.Title, attr.Description, attr.URL

	case "Merge Request Hook":
		switch {
		case attr.Action == "open" || attr.Action == "reopen":
			ev.Kind = forge.EventPROpened
			if attr.Action == "open" && mentions(attr.Description, bot) {
				ev.Kind = forge.EventMention
			}
		case attr.Action == "update" && attr.OldRev != "":
			// oldrev is only there when the update brought commits.
			ev.Kind = forge.EventPRUpdated
		case attr.Action == "update" && p.markedReady():
			ev.Kind = forge.EventPROpened
		case attr.Action == "merge" || attr.Action == "close":
			// Reported whoever did it: the fate of a merge request kōjō
			// merged itself counts too.
			ev.Kind, ev.Merged = forge.EventPRClosed, attr.Action == "merge"
		default:
			return ignored("action " + attr.Action)
		}
		if byBot && ev.Kind != forge.EventPRClosed {
			return ignored("caused by the bot")
		}
		ev.Number, ev.IsPR, ev.Title, ev.Text, ev.HTMLURL = attr.IID, true, attr.Title, attr.Description, attr.URL
		ev.Ref, ev.SHA = attr.SourceBranch, attr.LastCommit.ID

	case "Pipeline Hook":
		if attr.Status != "failed" {
			return ignored("status " + attr.Status)
		}
		if attr.Tag {
			return ignored("pipeline of a tag")
		}
		ev.Kind = forge.EventCheckFailed
		ev.Ref, ev.SHA, ev.HTMLURL = attr.Ref, attr.SHA, attr.URL
		ev.Title = "pipeline #" + strconv.FormatInt(attr.ID, 10)
		if mr := p.MergeRequest; mr != nil && mr.IID != 0 {
			ev.Number, ev.IsPR = mr.IID, true
			if mr.SourceBranch != "" {
				ev.Ref = mr.SourceBranch
			}
		}

	case "Push Hook":
		branch, ok := branchOfRef(p.Ref)
		if !ok || strings.Trim(p.After, "0") == "" {
			return ignored("not a push to a branch")
		}
		if byBot && strings.HasPrefix(branch, branchPrefix) {
			return ignored("the bot's own push")
		}
		ev.Kind = forge.EventPush
		ev.Ref, ev.SHA = branch, p.After
		if p.TotalCommitsCount <= len(p.Commits) {
			ev.ChangedPaths = changedPaths(p.Commits)
		}
	}
	return ev, nil
}

// handledHooks are the X-Gitlab-Event values ParseWebhook decodes.
var handledHooks = []string{
	"Note Hook", "Confidential Note Hook", "Issue Hook", "Confidential Issue Hook",
	"Merge Request Hook", "Pipeline Hook", "Push Hook",
}

// verifyToken compares the X-Gitlab-Token header with the secret in
// constant time. Both are hashed first, so the comparison does not leak the
// secret's length either. An empty secret verifies nothing.
func verifyToken(secret []byte, header string) error {
	if len(secret) == 0 {
		return fmt.Errorf("%w: no webhook secret is configured", forge.ErrBadSignature)
	}
	if header == "" {
		return fmt.Errorf("%w: missing %s", forge.ErrBadSignature, tokenHeader)
	}
	want := sha256.Sum256(secret)
	got := sha256.Sum256([]byte(header))
	if !hmac.Equal(got[:], want[:]) {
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

type hookCommit struct {
	Added    []string `json:"added"`
	Modified []string `json:"modified"`
	Removed  []string `json:"removed"`
}

type hookMR struct {
	IID          int    `json:"iid"`
	Title        string `json:"title"`
	SourceBranch string `json:"source_branch"`
	LastCommit   struct {
		ID string `json:"id"`
	} `json:"last_commit"`
}

// hookPayload is the union of the fields ParseWebhook reads from every hook
// it handles.
type hookPayload struct {
	User struct {
		Username string `json:"username"`
	} `json:"user"`
	// UserUsername is where a push names its author.
	UserUsername string `json:"user_username"`
	Project      struct {
		PathWithNamespace string `json:"path_with_namespace"`
	} `json:"project"`

	ObjectAttributes hookAttributes `json:"object_attributes"`
	Issue            *struct {
		IID   int    `json:"iid"`
		Title string `json:"title"`
	} `json:"issue"`
	MergeRequest *hookMR `json:"merge_request"`
	// Changes holds, per changed field, its previous and current value.
	Changes map[string]json.RawMessage `json:"changes"`

	// push
	Ref               string       `json:"ref"`
	After             string       `json:"after"`
	Commits           []hookCommit `json:"commits"`
	TotalCommitsCount int          `json:"total_commits_count"`
}

// hookAttributes is object_attributes: the note, issue, merge request or
// pipeline the hook is about.
type hookAttributes struct {
	ID     int64  `json:"id"`
	IID    int    `json:"iid"`
	Action string `json:"action"`
	URL    string `json:"url"`
	// note
	Note         string `json:"note"`
	NoteableType string `json:"noteable_type"`
	System       bool   `json:"system"`
	// Type is DiffNote for a comment on a line of the diff; Position
	// then says where.
	Type     string          `json:"type"`
	Position json.RawMessage `json:"position"`
	// issue, merge request
	Title        string `json:"title"`
	Description  string `json:"description"`
	SourceBranch string `json:"source_branch"`
	OldRev       string `json:"oldrev"`
	LastCommit   struct {
		ID string `json:"id"`
	} `json:"last_commit"`
	// pipeline
	Ref    string `json:"ref"`
	SHA    string `json:"sha"`
	Status string `json:"status"`
	Tag    bool   `json:"tag"`
}

// notePosition is where a DiffNote sits in a merge request's diff.
type notePosition struct {
	OldPath string `json:"old_path"`
	NewPath string `json:"new_path"`
	OldLine int    `json:"old_line"`
	NewLine int    `json:"new_line"`
}

// position returns the place of a comment on the diff, or nil for a comment
// on the merge request as a whole. A position that does not decode (it is
// absent, null, or of a shape this code does not know) is no position.
func (a *hookAttributes) position() *notePosition {
	if len(a.Position) == 0 {
		return nil
	}
	var pos notePosition
	if json.Unmarshal(a.Position, &pos) != nil || (pos.NewPath == "" && pos.OldPath == "") {
		return nil
	}
	return &pos
}

// markedReady reports whether a merge request update took it out of draft.
// Older GitLab versions call the field work_in_progress.
func (p *hookPayload) markedReady() bool {
	for _, field := range []string{"draft", "work_in_progress"} {
		var change struct {
			Previous bool `json:"previous"`
			Current  bool `json:"current"`
		}
		if raw, ok := p.Changes[field]; ok && json.Unmarshal(raw, &change) == nil && change.Previous && !change.Current {
			return true
		}
	}
	return false
}
