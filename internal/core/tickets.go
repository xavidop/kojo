package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// Issue trackers (Linear, Jira, Asana) are a surface of their own: a ticket
// assigned to kōjō's account, labelled with one of the labels kojo.yaml
// names, or a comment on one that mentions kōjō starts a session on the
// repository the ticket maps to (the repos object's tickets), and the
// result comes back to the ticket as a comment.
//
// Who may change code is decided here, as for chat: the tracker's adapter
// vouches for an email (one the tracker verified, or the one kojo.yaml maps
// the account to), and the rbac object's operator role for that email makes
// the request trusted. Anyone else's request is read-only.

// Bounds of what a ticket puts into a request, as for an issue a subagent
// reads with a tool: the description as an issue's body, each comment as a
// comment.
const (
	maxTicketDescription = 12000
	maxTicketComments    = 10
	maxTicketComment     = 4000
)

// HandleTicketEvent turns a verified tracker event into work. It returns
// ErrRejected (wrapped) for events kōjō does not act on; that is not a
// failure of the delivery.
func (e *Engine) HandleTicketEvent(ctx context.Context, t tracker.Tracker, ev tracker.Event) error {
	e.init()
	snap := e.Config.Snapshot("")
	// A change no person made (a tracker's automation or rule) has no
	// actor.
	who := firstNonEmpty(ev.Actor.Email, ev.Actor.ID, t.Name()+" automation")
	trusted := ev.Actor.Email != "" && config.RoleAtLeast(snap.RBAC.RolesOf(ev.Actor.Email), config.RoleOperator)

	tk, err := t.GetTicket(ctx, ev.TicketID)
	if errors.Is(err, tracker.ErrNotFound) {
		return e.reject(ctx, who, t.Name()+":"+ev.TicketID, "kōjō's account cannot read the ticket", nil)
	}
	if err != nil {
		return fmt.Errorf("read %s ticket %s: %w", t.Name(), ev.TicketID, err)
	}
	ref := &store.TicketRef{Tracker: t.Name(), ID: tk.ID, Key: tk.Key, URL: tk.URL}
	target := t.Name() + ":" + ref.Name()
	reply := func(text string) {
		if _, err := t.Comment(ctx, tk.ID, text); err != nil {
			e.Log.Warn("answer on a ticket", "tracker", t.Name(), "ticket", ref.Name(), "err", err)
		}
	}

	switch ev.Kind {
	case tracker.EventMentioned:
		// An operator's comment on a ticket whose session is at work goes
		// to that session (messages.go). Anyone else's is a request of its
		// own.
		if handled, err := e.ticketToSession(ctx, t, ev, ref, trusted); handled || err != nil {
			return err
		}
	case tracker.EventAssigned, tracker.EventLabeled:
		// Assigning a ticket and labelling it are one request: a ticket
		// with a session at work does not start another.
		open, err := e.Store.ListSessions(ctx, store.SessionFilter{Ticket: ref, Open: true, Limit: 1})
		if err != nil {
			return err
		}
		if len(open) > 0 {
			return e.reject(ctx, who, target, "a session is already working on the ticket", map[string]any{"session": open[0].ID, "kind": ev.Kind})
		}
	default:
		return fmt.Errorf("%w: event %s is not handled", ErrRejected, ev.Kind)
	}

	repos := ticketRepos(snap, tk)
	switch len(repos) {
	case 0:
		reply("kōjō did not start: this ticket belongs to no repository kōjō works on. An operator maps a Linear team or project, " +
			"a Jira project or an Asana project to a repository in the repos object (`tickets`).")
		return e.reject(ctx, who, target, "the ticket maps to no repository", map[string]any{"kind": ev.Kind})
	case 1:
	default:
		reply(fmt.Sprintf("kōjō did not start: this ticket belongs to %d repositories (%s), and kōjō works on one. "+
			"An operator can narrow a repository's `tickets` entry to a label, and the ticket then carries the label of the repository it is for.",
			len(repos), "`"+strings.Join(repos, "`, `")+"`"))
		return e.reject(ctx, who, target, "the ticket maps to several repositories", map[string]any{"kind": ev.Kind, "repos": repos})
	}

	title := tk.Title
	if tk.Key != "" {
		// The key in the title links the pull request to the ticket on
		// Linear and Jira, which read it from the pull request's title.
		title = tk.Key + ": " + title
	}
	req := store.Request{
		Surface: t.Name(), Kind: store.KindTicket, Repo: repos[0], Title: title, Text: ticketText(tk, ev),
		Actor:  store.Actor{ID: who, Name: ev.Actor.Name, Email: ev.Actor.Email, Trusted: trusted},
		Ticket: ref,
	}
	if ev.DeliveryID != "" {
		req.DedupeKey = t.Name() + ":" + ev.DeliveryID
	}
	if _, err := e.Submit(ctx, req); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			return fmt.Errorf("%w: delivery %s was already handled", ErrRejected, ev.DeliveryID)
		}
		return err
	}
	if trusted {
		if err := t.Move(ctx, tk.ID, tracker.StageStarted); err != nil {
			e.Log.Warn("move a ticket", "tracker", t.Name(), "ticket", ref.Name(), "err", err)
		}
	}
	return nil
}

// ticketRepos returns the enabled repositories a ticket maps to, sorted.
func ticketRepos(snap *config.Snapshot, tk *tracker.Ticket) []string {
	var out []string
	for id, r := range snap.Repos.Repos {
		if !r.Enabled {
			continue
		}
		if slices.ContainsFunc(r.Tickets, func(s config.TicketSource) bool { return ticketMatches(s, tk) }) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// ticketMatches reports whether a ticket is one of a source's: same
// tracker, team and project where the source names them, and the source's
// label among the ticket's. Names compare without case.
func ticketMatches(s config.TicketSource, tk *tracker.Ticket) bool {
	has := func(list []string, v string) bool {
		return slices.ContainsFunc(list, func(x string) bool { return strings.EqualFold(x, v) })
	}
	switch {
	case s.Tracker != tk.Tracker:
		return false
	case s.Team != "" && !strings.EqualFold(s.Team, tk.Team):
		return false
	case s.Project != "" && !has(tk.Projects, s.Project):
		return false
	case s.Label != "" && !has(tk.Labels, s.Label):
		return false
	}
	return true
}

// ticketText is the request a ticket makes: where it is, what it says, the
// latest comments and the comment that asked. All of it travels inside the
// untrusted fence (requestBody).
func ticketText(tk *tracker.Ticket, ev tracker.Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s ticket %s: %s\n", tk.Tracker, firstNonEmpty(tk.Key, tk.ID), tk.URL)
	if len(tk.Labels) > 0 {
		fmt.Fprintf(&b, "Labels: %s\n", strings.Join(tk.Labels, ", "))
	}
	if d := strings.TrimSpace(tk.Description); d != "" {
		b.WriteString("\n" + clipText(d, maxTicketDescription) + "\n")
	}
	comments := tk.Comments
	if len(comments) > maxTicketComments {
		comments = comments[len(comments)-maxTicketComments:]
	}
	if len(comments) > 0 {
		fmt.Fprintf(&b, "\nComments (%d of %d, oldest first):\n", len(comments), len(tk.Comments))
		for _, c := range comments {
			fmt.Fprintf(&b, "\n%s, %s:\n%s\n", firstNonEmpty(c.Author.Name, c.Author.ID), c.CreatedAt.UTC().Format(time.RFC3339),
				clipText(strings.TrimSpace(c.Body), maxTicketComment))
		}
	}
	switch ev.Kind {
	case tracker.EventMentioned:
		fmt.Fprintf(&b, "\nThe comment that asked kōjō, by %s:\n%s\n", firstNonEmpty(ev.Actor.Name, ev.Actor.ID), clipText(strings.TrimSpace(ev.Text), maxTicketComment))
	case tracker.EventAssigned:
		fmt.Fprintf(&b, "\n%s assigned the ticket to kōjō.\n", firstNonEmpty(ev.Actor.Name, ev.Actor.ID))
	case tracker.EventLabeled:
		fmt.Fprintf(&b, "\n%s added the label %s to the ticket.\n", firstNonEmpty(ev.Actor.Name, ev.Actor.ID), ev.Label)
	}
	return strings.TrimSpace(b.String())
}

// clipText cuts s to at most n bytes, at a character boundary, and says so.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return cutAt(s, n) + "…"
}

// ticketToSession gives an operator's comment on a ticket to the session
// working on it, instead of starting another. handled is false when no
// session takes it: the comment is then a request of its own.
func (e *Engine) ticketToSession(ctx context.Context, t tracker.Tracker, ev tracker.Event, ref *store.TicketRef, trusted bool) (handled bool, err error) {
	if !trusted {
		return false, nil
	}
	ses, err := e.listener(ctx, store.SessionFilter{Ticket: ref})
	if err != nil || ses == nil {
		// A go that came after the plan it answers closed (plan.go).
		late := err == nil && e.lateGo(ctx, store.SessionFilter{Ticket: ref}, ev.Text, func(id, text string) {
			_, _ = t.Comment(ctx, ref.ID, text+"\n\n"+ticketFooter(id))
		})
		return late, err
	}
	m := &store.SessionMessage{Surface: t.Name(), Text: ev.Text, CommentID: ev.CommentID, URL: ev.URL, Ticket: ref,
		Author: store.Actor{ID: firstNonEmpty(ev.Actor.Email, ev.Actor.ID), Name: ev.Actor.Name, Email: ev.Actor.Email, Trusted: true}}
	if ev.DeliveryID != "" {
		// The same key as the request it would otherwise have been.
		m.DedupeKey = t.Name() + ":" + ev.DeliveryID
	}
	answer := func(text string) {
		if _, err := t.Comment(ctx, ref.ID, text+"\n\n"+ticketFooter(ses.ID)); err != nil {
			e.Log.Warn("answer a message to a session", "session", ses.ID, "err", err)
		}
	}
	if redelivered(ses, m.DedupeKey) {
		return true, fmt.Errorf("%w: delivery %s was already handled", ErrRejected, ev.DeliveryID)
	}
	handled, _, err = e.tell(ctx, ses, m, answer)
	return handled, err
}

// ticketFooter closes what kōjō posts on a ticket. Trackers render no HTML,
// so it is plain text.
func ticketFooter(sessionID string) string {
	return "Posted by kōjō · session `" + sessionID + "`"
}

// ticket returns the tracker and ticket of the request, when it came from
// a configured tracker.
func (r *run) ticket() (tracker.Tracker, *store.TicketRef) {
	tk := r.ses.Request.Ticket
	if tk == nil {
		return nil, nil
	}
	t, ok := r.e.Trackers[tk.Tracker]
	if !ok {
		return nil, nil
	}
	return t, tk
}

// deliverTicket posts a message on the request's ticket. Once the session
// has opened a pull request, the ticket also moves to the status kojo.yaml
// names for review, if it names one.
func (r *run) deliverTicket(ctx context.Context, t tracker.Tracker, tk *store.TicketRef, text string) error {
	if r.confidential() {
		// Who can read a ticket is the tracker's business: the report of a
		// confidential skill (a security audit) is never posted there.
		text = "The report of this run is confidential and was not posted here. Maintainers can read it in the kōjō dashboard." + r.sessionLink()
	}
	_, done := r.step(ctx, "", store.StepSurface, "ticket comment", map[string]any{"tracker": tk.Tracker, "ticket": tk.Name()})
	url, err := t.Comment(ctx, tk.ID, text+"\n\n"+ticketFooter(r.ses.ID))
	if err != nil {
		done(nil, err)
		return fmt.Errorf("comment on %s ticket %s: %w", tk.Tracker, tk.Name(), err)
	}
	done(map[string]any{"url": url}, nil)
	if r.ses.Result != nil && r.ses.Result.URL == "" {
		r.ses.Result.URL = firstNonEmpty(url, tk.URL)
	}
	r.audit(ctx, "comment.post", tk.Tracker+":"+tk.Name(), map[string]any{"url": url})
	if r.st.PR != nil && r.ses.Request.Actor.Trusted {
		if err := t.Move(ctx, tk.ID, tracker.StageReview); err != nil {
			r.log.Warn("move a ticket", "tracker", tk.Tracker, "ticket", tk.Name(), "err", err)
		}
	}
	return nil
}

// ticketLines is the part of a pull request's description that names the
// request's ticket: a link, and on Linear a magic word with the key, which
// links the pull request and, when it says Fixes, completes the issue at
// merge. Jira links by the key in the title, Asana by the task's URL in the
// description.
func ticketLines(tk *store.TicketRef, closes bool) string {
	if tk == nil {
		return ""
	}
	var b strings.Builder
	switch tk.Tracker {
	case config.TrackerLinear:
		verb := "Refs"
		if closes {
			verb = "Fixes"
		}
		if tk.Key != "" {
			fmt.Fprintf(&b, "%s %s\n\n", verb, tk.Key)
		}
		fmt.Fprintf(&b, "Linear issue: [%s](%s)\n\n", tk.Name(), tk.URL)
	case config.TrackerJira:
		fmt.Fprintf(&b, "Jira issue: [%s](%s)\n\n", tk.Name(), tk.URL)
	case config.TrackerAsana:
		fmt.Fprintf(&b, "Asana task: %s\n\n", tk.URL)
	default:
		fmt.Fprintf(&b, "Ticket: %s\n\n", tk.URL)
	}
	return b.String()
}
