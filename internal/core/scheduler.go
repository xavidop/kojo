package core

import (
	"context"
	"errors"
	"fmt"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// RunScheduler fires schedules until ctx ends. Every replica runs this loop;
// only the one holding the leader lock fires, so a schedule fires once.
func (e *Engine) RunScheduler(ctx context.Context) error {
	e.init()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		if _, err := e.Tick(ctx, time.Now()); err != nil && ctx.Err() == nil {
			e.Log.Error("scheduler", "err", err)
		}
		e.improveWhenDue(ctx, time.Now())
		// Campaigns move on at every replica's tick: their row lock and
		// dedupe keys keep two replicas from starting a repository twice
		// (campaign_run.go).
		if err := e.feedCampaigns(ctx); err != nil && ctx.Err() == nil {
			e.Log.Error("campaigns", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Tick fires every schedule that is due at now and returns how many sessions
// it enqueued. It does nothing when another replica leads.
func (e *Engine) Tick(ctx context.Context, now time.Time) (int, error) {
	e.init()
	release, ok, err := e.Store.TryLead(ctx, "scheduler")
	if err != nil || !ok {
		return 0, err
	}
	defer release()

	fired := 0
	var errs []error
	for _, sc := range e.Config.Schedules() {
		if !sc.IsEnabled() {
			continue
		}
		n, err := e.fire(ctx, sc, now)
		fired += n
		if err != nil {
			errs = append(errs, fmt.Errorf("schedule %s: %w", sc.Key(), err))
		}
	}
	return fired, errors.Join(errs...)
}

func (e *Engine) fire(ctx context.Context, sc config.ScopedSchedule, now time.Time) (int, error) {
	sched, err := config.ParseCron(sc.Cron, sc.Timezone)
	if err != nil {
		return 0, err
	}
	state, err := e.Store.GetScheduleState(ctx, sc.Key())
	if errors.Is(err, store.ErrNotFound) {
		// First sight of the schedule: it starts counting from now. A new
		// schedule does not fire for times before it existed.
		return 0, e.Store.PutScheduleState(ctx, store.ScheduleState{Key: sc.Key(), LastRun: now})
	}
	if err != nil {
		return 0, err
	}
	due := sched.Next(state.LastRun)
	if due.After(now) {
		return 0, nil
	}
	// Runs missed while kōjō was down collapse into one.
	snap := e.Config.Snapshot("")
	var repos []string
	switch {
	case strings.HasPrefix(sc.Scope, "repo:"):
		repos = []string{strings.TrimPrefix(sc.Scope, "repo:")}
	case len(sc.Repos) > 0:
		repos = sc.Repos
	default:
		for id, r := range snap.Repos.Repos {
			if r.Enabled {
				repos = append(repos, id)
			}
		}
		sort.Strings(repos)
	}
	fired, last := 0, ""
	var errs []error
	for _, repo := range repos {
		if !snap.RepoEnabled(repo) {
			continue
		}
		req := store.Request{
			Surface: "schedule", Kind: store.KindSchedule, Repo: repo, Skill: sc.Skill,
			Title: "Scheduled: " + sc.Name,
			Text:  firstNonEmpty(sc.Prompt, "Scheduled run of "+sc.Skill+"."),
			// Schedules are created by operators (or by a maintainer in
			// git), so their runs may write.
			Actor:     store.Actor{ID: "schedule:" + sc.Key(), Trusted: true},
			DedupeKey: fmt.Sprintf("schedule:%s:%s:%d", sc.Key(), repo, due.Unix()),
		}
		if sc.Notify != "" {
			surface, channel := notifyTarget(sc.Notify, e.Chats)
			req.Thread = &store.ThreadRef{Surface: surface, Channel: channel}
		}
		ses, err := e.Submit(ctx, req)
		switch {
		case errors.Is(err, store.ErrDuplicate):
		case err != nil:
			errs = append(errs, err)
		default:
			fired++
			last = ses.ID
		}
	}
	if err := e.Store.PutScheduleState(ctx, store.ScheduleState{Key: sc.Key(), LastRun: now, LastSession: firstNonEmpty(last, state.LastSession)}); err != nil {
		errs = append(errs, err)
	}
	if fired > 0 {
		e.Log.Info("schedule fired", "schedule", sc.Key(), "sessions", fired)
	}
	return fired, errors.Join(errs...)
}

// RunReaper removes expired sandboxes every few minutes: the safety net for
// sandboxes whose session died without cleaning up. It does nothing when the
// driver has no reaper (Engine.Reap is nil).
func (e *Engine) RunReaper(ctx context.Context) error {
	e.init()
	if e.Reap == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := e.Reap(ctx); err != nil && ctx.Err() == nil {
				e.Log.Warn("reap sandboxes", "err", err)
			}
		}
	}
}

// notifyTarget splits a schedule's notify value into the chat surface and
// the channel. "mattermost:town-square" names the surface; a bare channel
// goes to the only configured chat surface, and to Slack when there are
// several or none.
func notifyTarget(notify string, chats map[string]chat.Adapter) (surface, channel string) {
	if name, rest, ok := strings.Cut(notify, ":"); ok {
		if _, known := chats[name]; known && rest != "" {
			return name, rest
		}
	}
	if len(chats) == 1 {
		for name := range chats {
			return name, notify
		}
	}
	return "slack", notify
}
