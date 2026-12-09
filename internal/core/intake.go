package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// ErrRejected is returned by the intake functions for a request kōjō will
// not act on: a repository that is not enabled, an actor without the
// permission to trigger work.
var ErrRejected = errors.New("request rejected")

// Submit enqueues a request and wakes a worker. Every surface ends here.
func (e *Engine) Submit(ctx context.Context, req store.Request) (*store.Session, error) {
	e.init()
	if strings.TrimSpace(req.Text) == "" && req.Skill == "" {
		return nil, fmt.Errorf("%w: the request has neither text nor a skill", ErrRejected)
	}
	if req.Engine != "" {
		if err := config.CheckEngineChoice(req.Engine); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrRejected, err)
		}
		if !req.Actor.Trusted {
			return nil, e.reject(ctx, req.Actor.ID, req.Repo, "engine_untrusted", map[string]any{"engine": req.Engine})
		}
	}
	if req.DraftID != "" && !req.DryRun {
		return nil, fmt.Errorf("%w: drafts never run in real sessions", ErrRejected)
	}
	if req.Repo != "" {
		if _, err := skills.ParseRepoID(req.Repo); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrRejected, err)
		}
		// Dry runs too: a skill test must not be a way to read a repository
		// the factory was not enabled on.
		if !e.Config.Snapshot(req.Repo).RepoEnabled(req.Repo) {
			return nil, fmt.Errorf("%w: repository %s is not enabled", ErrRejected, req.Repo)
		}
	}
	// Reference repositories: trusted requests only, enabled ones only.
	if _, err := e.checkReferences(&req); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	// A session of an eval from a repository's history (history.go).
	if err := checkHistory(&req); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	// Linked repositories a request names: trusted requests only, enabled
	// ones only, none in the way of another.
	if _, err := e.checkLinked(&req, e.Config.Snapshot(req.Repo)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	// Who the session counts against in settings/limits people. Worked out
	// here, from the actor and the identities, so a person is never taken
	// from a surface or a client.
	req.Person = requester(e.Config.Snapshot("").Memory, req)
	ses, err := e.Store.Enqueue(ctx, req)
	if err != nil {
		return nil, err
	}
	e.Metrics.requestAccepted(req.Surface, req.Kind)
	e.Wake()
	return ses, nil
}

func (e *Engine) reject(ctx context.Context, actor, target, reason string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	detail["reason"] = reason
	d, _ := json.Marshal(detail)
	_ = e.Store.AppendAudit(ctx, store.AuditEntry{Actor: actor, Action: "request.reject", Target: target, Detail: d})
	e.Metrics.requestRejected(reason)
	return fmt.Errorf("%w: %s", ErrRejected, reason)
}

// HandleForgeEvent turns a verified webhook event into work. It returns
// ErrRejected (wrapped) for events kōjō ignores; that is not a failure of
// the delivery.
//
// Who may trigger what is decided here, before anything is queued: a mention
// only starts work when its author has the repository's trigger permission,
// and events nobody asked for (a new issue, a new pull request) only run the
// skill an operator configured for them, without write access. A failed
// check on one of kōjō's own pull requests is the exception the repository
// opts into: it continues that pull request with the trust of whoever asked
// for it, if they still have it (followup.go).
func (e *Engine) HandleForgeEvent(ctx context.Context, f forge.Forge, ev *forge.Event) error {
	e.init()
	repoID := ev.Repo.String()
	snap := e.Config.Snapshot(repoID)
	if !snap.RepoEnabled(repoID) {
		return e.reject(ctx, ev.Actor, repoID, "repository is not enabled", map[string]any{"kind": ev.Kind})
	}

	if ev.Kind == forge.EventPush {
		// A push to the default branch may have changed .factory/.
		info, err := f.GetRepo(ctx, ev.Repo)
		if err != nil {
			return err
		}
		if ev.Ref != "" && strings.TrimPrefix(ev.Ref, "refs/heads/") != info.DefaultBranch {
			return fmt.Errorf("%w: push to a branch other than %s", ErrRejected, info.DefaultBranch)
		}
		_, err = e.Skills.SyncRepo(ctx, e.Store, repoID, snap)
		return err
	}
	if ev.Kind == forge.EventPRUpdated {
		// kōjō's own commits are neither a person's edit nor a reason to
		// run auto.pr_updated again, which would loop on its own push.
		own, err := ownAccount(ctx, f, ev.Actor)
		if err != nil {
			return err
		}
		if own {
			return fmt.Errorf("%w: new commits pushed by kōjō's own account start nothing", ErrRejected)
		}
	}
	if ev.Kind == forge.EventPRClosed && ev.Merged {
		// A merge also starts the follow-ups its repository configures
		// (on_merge), whoever opened the pull request.
		if err := e.followMerge(ctx, f, ev, snap); err != nil {
			return err
		}
	}

	// What happens to kōjō's own pull requests after their sessions ended:
	// their fate is recorded, and a maintainer's review of one is something
	// to learn from. Neither starts a skill.
	switch {
	case ev.Kind == forge.EventPRClosed:
		// The pull request of a curator's proposal decides the proposal
		// (curate_git.go).
		if handled, err := e.knowledgePullRequestClosed(ctx, repoID, ev.Number, ev.Merged, ev.Actor); handled || err != nil {
			return err
		}
		return e.pullRequestClosed(ctx, repoID, ev.Number, ev.Merged, ev.Actor)
	case ev.Kind.IsFeedback():
		return e.handleFeedback(ctx, f, ev, snap)
	case ev.Kind == forge.EventPRUpdated:
		e.pullRequestEdited(ctx, repoID, ev)
	}

	req := store.Request{
		Surface: f.Name(), Repo: repoID, Number: ev.Number, IsPR: ev.IsPR, Title: ev.Title, Text: ev.Text,
		CommentID: ev.CommentID, Ref: ev.Ref, SHA: ev.SHA,
		Actor: store.Actor{ID: ev.Actor}, Confidential: ev.Confidential,
	}
	if ev.DeliveryID != "" {
		req.DedupeKey = f.Name() + ":" + ev.DeliveryID
	}

	// A failed check on one of kōjō's own pull requests is a follow-up on
	// it where the repository opts in (followup.go); whoever caused the
	// event does not matter then.
	if ev.Kind == forge.EventCheckFailed {
		if queued, err := e.checkFollowUp(ctx, f, ev, snap); queued || err != nil {
			return err
		}
		// A failed check on the default branch's head queues one draft
		// fix where the repository opts in (branchred.go).
		if queued, err := e.branchRed(ctx, f, ev, snap); queued || err != nil {
			return err
		}
	}

	perm, err := f.Permission(ctx, ev.Repo, ev.Actor)
	if err != nil {
		return fmt.Errorf("permission of %s on %s: %w", ev.Actor, repoID, err)
	}
	trusted := perm.AtLeast(forge.Permission(snap.MergePolicy.TriggerPermission))

	switch ev.Kind {
	case forge.EventMention:
		if !trusted {
			return e.reject(ctx, ev.Actor, repoID, "the author lacks the permission to trigger kōjō",
				map[string]any{"has": perm, "needs": snap.MergePolicy.TriggerPermission, "number": ev.Number})
		}
		// A session already working on this issue or pull request gets the
		// mention as a message instead (messages.go).
		if handled, err := e.mentionToSession(ctx, f, ev); handled || err != nil {
			return err
		}
		req.Kind, req.Actor.Trusted = store.KindMention, true
		// On one of kōjō's own pull requests, the work goes on there
		// (followup.go).
		if err := e.mentionFollowUp(ctx, f, ev, snap, &req); err != nil {
			return err
		}
		if err := e.mentionReference(ctx, f, ev, &req); err != nil {
			return err
		}
	case forge.EventIssueOpened, forge.EventPROpened, forge.EventPRUpdated, forge.EventCheckFailed:
		list := snap.Repos.Repos[repoID].Auto[string(ev.Kind)]
		if len(list) == 0 {
			return fmt.Errorf("%w: no automatic skill is configured for %s on %s", ErrRejected, ev.Kind, repoID)
		}
		// Nobody asked: each configured skill runs in a session of its
		// own, and may only change code when the event's author could have
		// asked for that.
		req.Kind, req.Actor.Trusted = string(ev.Kind), trusted
		if req.Text == "" {
			req.Text = ev.Title
		}
		return e.submitAuto(ctx, req, list)
	default:
		return fmt.Errorf("%w: event %s is not handled", ErrRejected, ev.Kind)
	}
	_, err = e.Submit(ctx, req)
	if errors.Is(err, store.ErrDuplicate) {
		return fmt.Errorf("%w: delivery %s was already handled", ErrRejected, ev.DeliveryID)
	}
	return err
}

var repoMentionRE = regexp.MustCompile(`(?i)\b(?:repo(?:sitory)?[:= ]\s*)?((?:github|gitlab|forgejo|bitbucket)/[\w.-]+(?:/[\w.-]+)+)`)

// OnMessage implements chat.Handler: a DM or a mention becomes a request.
//
// The sender's role in kōjō decides what the request may do: operators and
// admins may trigger write actions, everyone else gets read-only answers.
func (e *Engine) OnMessage(ctx context.Context, m chat.Incoming) error {
	e.init()
	snap := e.Config.Snapshot("")
	roles := chatRoles(snap.RBAC.RolesOf(m.UserEmail), m.Roles)
	// An operator's message in the thread of a session at work goes to that
	// session (messages.go). Anyone else's is a request of its own.
	if handled, err := e.chatToSession(ctx, m, config.RoleAtLeast(roles, config.RoleOperator)); handled || err != nil {
		if errors.Is(err, ErrRejected) {
			return nil // a message delivered twice
		}
		return err
	}
	req := store.Request{
		Surface: m.Thread.Surface, Kind: store.KindChat, Text: m.Text,
		Actor:     store.Actor{ID: firstNonEmpty(m.UserEmail, m.UserID), Name: m.UserName, Email: m.UserEmail, Trusted: config.RoleAtLeast(roles, config.RoleOperator)},
		Thread:    &store.ThreadRef{Surface: m.Thread.Surface, Channel: m.Thread.Channel, ThreadID: firstNonEmpty(m.Thread.ThreadID, m.MessageID)},
		DedupeKey: m.Thread.Surface + ":" + m.Thread.Channel + ":" + m.MessageID,
	}
	// The repository: named in the message, or the only enabled one.
	if match := repoMentionRE.FindStringSubmatch(m.Text); match != nil && snap.RepoEnabled(match[1]) {
		req.Repo = match[1]
	} else {
		var enabled []string
		for id, r := range snap.Repos.Repos {
			if r.Enabled {
				enabled = append(enabled, id)
			}
		}
		if len(enabled) == 1 {
			req.Repo = enabled[0]
		}
	}
	_, err := e.Submit(ctx, req)
	if errors.Is(err, store.ErrDuplicate) {
		return nil
	}
	return err
}

// chatRoles joins the roles the rbac object gives a chat user's email with
// the ones the chat surface vouches for. Anything that is not a kōjō role
// is dropped.
func chatRoles(fromEmail, fromSurface []string) []string {
	out := append([]string(nil), fromEmail...)
	for _, r := range fromSurface {
		switch r {
		case config.RoleViewer, config.RoleSkillEdit, config.RoleOperator, config.RoleAdmin:
			out = append(out, r)
		}
	}
	return out
}

// OnAction implements chat.Handler: a click on an approval button.
func (e *Engine) OnAction(ctx context.Context, a chat.Action) error {
	e.init()
	ap, err := e.Store.GetApproval(ctx, a.ApprovalID)
	if err != nil {
		return err
	}
	who := firstNonEmpty(a.UserEmail, a.UserID)
	ad := e.Chats[a.Message.Thread.Surface]
	resolve := func(outcome string) {
		if ad == nil {
			return
		}
		if err := ad.ResolveApproval(ctx, a.Message, chatApproval(ap), outcome); err != nil {
			e.Log.Warn("resolve approval message", "err", err)
		}
	}
	// Only operators and admins decide. A click from anyone else changes
	// nothing and the buttons stay.
	roles := chatRoles(e.Config.Snapshot("").RBAC.RolesOf(a.UserEmail), a.Roles)
	if !config.RoleAtLeast(roles, config.RoleOperator) {
		_ = e.reject(ctx, who, "approval:"+ap.ID, "the user lacks the operator role", nil)
		if ad != nil {
			_, _ = ad.Post(ctx, a.Message.Thread, chat.Outgoing{Text: fmt.Sprintf("%s cannot decide this: it needs the operator role in kōjō.", firstNonEmpty(a.UserName, who))})
		}
		return nil
	}
	status := approvalDenied
	if a.Value == "approve" {
		status = approvalApproved
	}
	// A question whose deadline passed is closed, even when no worker has
	// acted on it yet: the click changes nothing.
	if ap.Status == approvalPending && !ap.Deadline.IsZero() && !e.now().Before(ap.Deadline) {
		if ap, err = e.expireApproval(ctx, ap); err != nil {
			return err
		}
	}
	if ap.Status == approvalExpired {
		e.answerLate(ctx, ad, a, ap, who)
		return nil
	}
	decided, err := e.Store.DecideApproval(ctx, ap.ID, status, who)
	if errors.Is(err, store.ErrConflict) {
		// Already decided; the first decision stands. When that was the
		// deadline, the person is told.
		if cur, gerr := e.Store.GetApproval(ctx, ap.ID); gerr == nil && cur.Status == approvalExpired {
			e.answerLate(ctx, ad, a, cur, who)
		}
		return nil
	}
	if err != nil {
		return err
	}
	d, _ := json.Marshal(map[string]string{"kind": ap.Kind, "status": status})
	_ = e.Store.AppendAudit(ctx, store.AuditEntry{Actor: who, SessionID: ap.SessionID, Action: "approval.decide", Target: ap.ID, Detail: d})

	if ap.Kind == approvalSchedule && status == "approved" {
		if err := e.addSchedule(ctx, decided, who); err != nil {
			resolve("Could not create the schedule: " + err.Error())
			return nil
		}
	}
	verb := map[string]string{"approved": "Approved", "denied": "Denied"}[status]
	resolve(fmt.Sprintf("%s by %s", verb, firstNonEmpty(a.UserName, who)))
	e.Wake()
	return nil
}

// addSchedule stores a confirmed schedule proposal as a new revision of the
// org's schedules, authored by whoever approved it.
func (e *Engine) addSchedule(ctx context.Context, ap *store.Approval, who string) error {
	start, end := strings.Index(ap.Text, "```json\n"), strings.LastIndex(ap.Text, "\n```")
	if start < 0 || end < start {
		return errors.New("the proposal carries no schedule")
	}
	var sc config.Schedule
	if err := json.Unmarshal([]byte(ap.Text[start+8:end]), &sc); err != nil {
		return err
	}
	var cur config.Schedules
	if rev, ok := e.Config.Active(store.ScopeOrg, config.ObjSchedules); ok {
		_ = json.Unmarshal(rev.Content, &cur)
	}
	for _, s := range cur.Schedules {
		if s.Name == sc.Name {
			return fmt.Errorf("a schedule named %s already exists", sc.Name)
		}
	}
	cur.Schedules = append(cur.Schedules, sc)
	_, err := e.Config.Put(ctx, store.ScopeOrg, config.ObjSchedules, cur, who, "schedule "+sc.Name+" proposed in chat")
	return err
}

// namedCredential resolves a named API key of kojo.yaml for the hosts the
// reference lists. It needs hosts: a key with no host to set it on would be
// of no use, and naming none is more likely a mistake than a wish. A host
// outside the credential's own hosts, when kojo.yaml lists some, is refused
// (config.NamedCredential.AllowsHost). A
// reference with a header of its own (an engine's key) is sent in that
// header and format instead of the credential's; one marked GitFetch (a
// CLI plugin's) is set on git's fetch only.
func namedCredential(ref sandbox.CredentialRef, nc config.NamedCredential) ([]sandbox.HostCredential, error) {
	if len(ref.Hosts) == 0 {
		return nil, fmt.Errorf("credential %s: the reference names no hosts to set it on", ref.Name)
	}
	// kojo.yaml may list the only hosts the credential is for. Every use
	// in the core comes through here, an engine's key, a url MCP server's
	// header, a command server's, a plugin's and a kit's alike, so a day-2
	// object cannot send it anywhere else.
	for _, h := range ref.Hosts {
		if !nc.AllowsHost(h) {
			return nil, nc.HostsError(ref.Name, h)
		}
	}
	if ref.Header != "" {
		// The reference says how the value is sent: an engine's key goes in
		// the header its CLI sends (engineCredential), whatever the
		// credential's own header says, which kits and MCP servers use.
		nc.Header, nc.Format = ref.Header, ref.Format
	}
	out := make([]sandbox.HostCredential, 0, len(ref.Hosts))
	for _, h := range ref.Hosts {
		out = append(out, sandbox.HostCredential{
			Name: ref.Name, Host: h, Header: nc.HeaderName(), Value: nc.HeaderValue(),
			Placeholder: sandbox.Placeholder(ref.Name),
			// A plugin's credential (agentplugins.go) only fetches.
			ReadOnly: ref.GitFetch, GitFetch: ref.GitFetch,
		})
	}
	return out, nil
}

// Credentials returns the engine as the sandbox drivers' credential source.
// A credential named after a forge resolves to clone credentials for the
// session's own repository, or for one of its reference or linked
// repositories while the core clones that one (credentialRepo). The proxy only sets them on
// requests that cannot write (HostCredential.ReadOnly). On GitHub they are
// also short-lived and scoped to that repository; on GitLab and Forgejo they
// are the configured token. A name from kojo.yaml's `credentials` resolves to its key for the
// hosts the reference lists, in its own header or, for an engine's key, the
// header the engine's CLI sends (namedCredential). Nothing else resolves, so a kit cannot name its
// way to another secret.
func (e *Engine) Credentials() sandbox.CredentialSource {
	return sandbox.CredentialSourceFunc(func(ctx context.Context, sessionID string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		f, ok := e.Forges[ref.Name]
		if !ok {
			if nc, named := e.NamedCredentials[ref.Name]; named {
				return namedCredential(ref, nc)
			}
			return nil, fmt.Errorf("credential %q is not known to this deployment", ref.Name)
		}
		ses, err := e.Store.GetSession(ctx, sessionID)
		if err != nil {
			return nil, fmt.Errorf("credential %s: session %s: %w", ref.Name, sessionID, err)
		}
		target, err := e.credentialRepo(ctx, ses, ref.Name)
		if err != nil {
			return nil, err
		}
		repo, err := skills.ParseRepoID(target)
		if err != nil {
			return nil, err
		}
		creds, err := f.CloneCredentials(ctx, repo)
		if err != nil {
			return nil, fmt.Errorf("credential %s: %w", ref.Name, err)
		}
		if len(ref.Hosts) == 0 {
			return creds, nil
		}
		var out []sandbox.HostCredential
		for _, c := range creds {
			if contains(ref.Hosts, c.Host) {
				out = append(out, c)
			}
		}
		return out, nil
	})
}
