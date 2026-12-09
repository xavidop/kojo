package storetest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

func reqIn(repo, kind, text string) store.Request {
	r := req(text)
	r.Repo, r.Kind = repo, kind
	return r
}

// reqBy is a request on repo that counts against person ("" for none).
func reqBy(repo, person, text string) store.Request {
	r := reqIn(repo, store.KindManual, text)
	r.Person = person
	return r
}

func enqueue(t *testing.T, s store.Store, r store.Request) *store.Session {
	t.Helper()
	ses, err := s.Enqueue(context.Background(), r)
	require.NoError(t, err)
	return ses
}

func claimWithin(t *testing.T, s store.Store, worker string, caps store.Caps) *store.Session {
	t.Helper()
	ses, err := s.ClaimWithin(context.Background(), worker, time.Minute, caps)
	require.NoError(t, err)
	return ses
}

// testCaps: a queued session over a cap stays queued, in its place, and runs
// once a slot frees; other repositories, teams and triggers are not held.
func testCaps(t *testing.T, s store.Store) {
	ctx := context.Background()
	const api, web, docs = "forgejo/acme/api", "forgejo/acme/web", "forgejo/acme/docs"

	t.Run("repository", func(t *testing.T) {
		caps := store.Caps{Repos: map[string]int{api: 1}}
		a1 := enqueue(t, s, reqIn(api, store.KindManual, "api one"))
		a2 := enqueue(t, s, reqIn(api, store.KindManual, "api two"))
		w1 := enqueue(t, s, reqIn(web, store.KindManual, "web one"))

		got := claimWithin(t, s, "w1", caps)
		require.NotNil(t, got)
		assert.Equal(t, a1.ID, got.ID)
		got = claimWithin(t, s, "w2", caps)
		require.NotNil(t, got)
		assert.Equal(t, w1.ID, got.ID, "api is at its cap: its second session is passed over, not another repository's")
		assert.Nil(t, claimWithin(t, s, "w3", caps), "nothing else may start")
		held, err := s.GetSession(ctx, a2.ID)
		require.NoError(t, err)
		assert.Equal(t, store.SessionQueued, held.Status, "a held session stays queued")

		require.NoError(t, s.Release(ctx, a1.ID, "w1", store.SessionSucceeded, time.Time{}))
		got = claimWithin(t, s, "w3", caps)
		require.NotNil(t, got)
		assert.Equal(t, a2.ID, got.ID, "the held session runs once a slot frees")
		require.NoError(t, s.Release(ctx, a2.ID, "w3", store.SessionSucceeded, time.Time{}))
		require.NoError(t, s.Release(ctx, w1.ID, "w2", store.SessionSucceeded, time.Time{}))
	})

	t.Run("team", func(t *testing.T) {
		caps := store.Caps{Teams: map[string]int{"platform": 1}, TeamOf: map[string]string{api: "platform", web: "platform"}}
		a := enqueue(t, s, reqIn(api, store.KindManual, "team api"))
		w := enqueue(t, s, reqIn(web, store.KindManual, "team web"))
		d := enqueue(t, s, reqIn(docs, store.KindManual, "no team"))

		got := claimWithin(t, s, "w1", caps)
		require.NotNil(t, got)
		assert.Equal(t, a.ID, got.ID)
		got = claimWithin(t, s, "w2", caps)
		require.NotNil(t, got)
		assert.Equal(t, d.ID, got.ID, "the team is at its cap; a repository of no team is not held")
		assert.Nil(t, claimWithin(t, s, "w3", caps))

		// A waiting session whose time came is held the same way.
		require.NoError(t, s.Release(ctx, d.ID, "w2", store.SessionSucceeded, time.Time{}))
		require.NoError(t, s.Release(ctx, a.ID, "w1", store.SessionWaiting, time.Now().Add(-time.Second)))
		got = claimWithin(t, s, "w1", caps)
		require.NotNil(t, got)
		assert.Equal(t, a.ID, got.ID, "the waiting session is older than the queued one")
		assert.Nil(t, claimWithin(t, s, "w2", caps), "the team is full again")
		require.NoError(t, s.Release(ctx, a.ID, "w1", store.SessionSucceeded, time.Time{}))
		got = claimWithin(t, s, "w2", caps)
		require.NotNil(t, got)
		assert.Equal(t, w.ID, got.ID)
		require.NoError(t, s.Release(ctx, w.ID, "w2", store.SessionSucceeded, time.Time{}))
	})

	t.Run("trigger", func(t *testing.T) {
		caps := store.Caps{Triggers: map[string]int{store.KindEval: 1}}
		e1 := enqueue(t, s, reqIn("", store.KindEval, "eval one"))
		e2 := enqueue(t, s, reqIn("", store.KindEval, "eval two"))
		m := enqueue(t, s, reqIn(api, store.KindManual, "manual"))

		got := claimWithin(t, s, "w1", caps)
		require.NotNil(t, got)
		assert.Equal(t, e1.ID, got.ID)
		got = claimWithin(t, s, "w2", caps)
		require.NotNil(t, got)
		assert.Equal(t, m.ID, got.ID, "evals are at their cap; a manual session is not held")
		assert.Nil(t, claimWithin(t, s, "w3", caps))
		for id, w := range map[string]string{e1.ID: "w1", m.ID: "w2"} {
			require.NoError(t, s.Release(ctx, id, w, store.SessionSucceeded, time.Time{}))
		}
		got = claimWithin(t, s, "w3", caps)
		require.NotNil(t, got)
		assert.Equal(t, e2.ID, got.ID)
		require.NoError(t, s.Release(ctx, e2.ID, "w3", store.SessionSucceeded, time.Time{}))
	})

	t.Run("a lost lock is taken back", func(t *testing.T) {
		caps := store.Caps{Repos: map[string]int{api: 1}}
		a := enqueue(t, s, reqIn(api, store.KindManual, "worker dies"))
		dead, err := s.ClaimWithin(ctx, "w-dead", 10*time.Millisecond, caps)
		require.NoError(t, err)
		require.NotNil(t, dead)
		require.Equal(t, a.ID, dead.ID)
		time.Sleep(60 * time.Millisecond)
		got := claimWithin(t, s, "w1", caps)
		require.NotNil(t, got, "the session already counts as running: the cap does not keep it from being resumed")
		assert.Equal(t, a.ID, got.ID)
		assert.Equal(t, 2, got.Attempts)
		require.NoError(t, s.Release(ctx, a.ID, "w1", store.SessionSucceeded, time.Time{}))
	})

	t.Run("person", func(t *testing.T) {
		caps := store.Caps{People: map[string]int{"bo@acme.test": 1}}
		b1 := enqueue(t, s, reqBy(api, "bo@acme.test", "bo one"))
		b2 := enqueue(t, s, reqBy(api, "bo@acme.test", "bo two"))
		a1 := enqueue(t, s, reqBy(web, "ana@acme.test", "ana one"))

		got := claimWithin(t, s, "w1", caps)
		require.NotNil(t, got)
		assert.Equal(t, b1.ID, got.ID)
		assert.Equal(t, "bo@acme.test", got.Person, "the person is stored with the session")
		got = claimWithin(t, s, "w2", caps)
		require.NotNil(t, got)
		assert.Equal(t, a1.ID, got.ID, "bo is at his cap: his second session is passed over, not ana's")
		assert.Nil(t, claimWithin(t, s, "w3", caps))
		held, err := s.GetSession(ctx, b2.ID)
		require.NoError(t, err)
		assert.Equal(t, store.SessionQueued, held.Status)
		assert.Equal(t, "bo@acme.test", held.Person)

		require.NoError(t, s.Release(ctx, b1.ID, "w1", store.SessionSucceeded, time.Time{}))
		got = claimWithin(t, s, "w3", caps)
		require.NotNil(t, got)
		assert.Equal(t, b2.ID, got.ID, "the held session runs once bo's slot frees")
		require.NoError(t, s.Release(ctx, b2.ID, "w3", store.SessionSucceeded, time.Time{}))
		require.NoError(t, s.Release(ctx, a1.ID, "w2", store.SessionSucceeded, time.Time{}))
	})

	t.Run("person default", func(t *testing.T) {
		caps := store.Caps{PersonDefault: 1, People: map[string]int{"cy@acme.test": 0}}
		a1 := enqueue(t, s, reqBy(api, "ana@acme.test", "ana one"))
		enqueue(t, s, reqBy(api, "ana@acme.test", "ana two"))
		c1 := enqueue(t, s, reqBy(web, "cy@acme.test", "cy one"))
		c2 := enqueue(t, s, reqBy(web, "cy@acme.test", "cy two"))

		var got []string
		for i := 0; i < 4; i++ {
			ses := claimWithin(t, s, "w"+string(rune('a'+i)), caps)
			if ses == nil {
				break
			}
			got = append(got, ses.ID)
		}
		assert.Equal(t, []string{a1.ID, c1.ID, c2.ID}, got, "ana is at the default cap; cy's empty entry exempts her from the default")
		for i, id := range got {
			require.NoError(t, s.Release(ctx, id, "w"+string(rune('a'+i)), store.SessionSucceeded, time.Time{}))
		}
		rest := claimWithin(t, s, "w-drain", store.Caps{})
		require.NotNil(t, rest)
		require.NoError(t, s.Release(ctx, rest.ID, "w-drain", store.SessionSucceeded, time.Time{}))
	})

	t.Run("no person", func(t *testing.T) {
		caps := store.Caps{PersonDefault: 1}
		var ids []string
		for _, text := range []string{"event one", "event two", "event three"} {
			ids = append(ids, enqueue(t, s, reqBy(api, "", text)).ID)
		}
		for i, want := range ids {
			got := claimWithin(t, s, "w"+string(rune('a'+i)), caps)
			require.NotNil(t, got, "a session without a person is never held by a person's cap")
			assert.Equal(t, want, got.ID)
		}
		for i, id := range ids {
			require.NoError(t, s.Release(ctx, id, "w"+string(rune('a'+i)), store.SessionSucceeded, time.Time{}))
		}
	})

	t.Run("no caps", func(t *testing.T) {
		a := enqueue(t, s, reqIn(api, store.KindManual, "free one"))
		b := enqueue(t, s, reqIn(api, store.KindManual, "free two"))
		for _, want := range []string{a.ID, b.ID} {
			got := claimWithin(t, s, "w1", store.Caps{Repos: map[string]int{api: 0}})
			require.NotNil(t, got)
			assert.Equal(t, want, got.ID, "a cap of 0 is no cap")
			require.NoError(t, s.Release(ctx, got.ID, "w1", store.SessionSucceeded, time.Time{}))
		}
	})
}

// testCapsRace: workers that claim at the same moment never start more
// sessions than a cap allows. Two workers and a cap of 1, round after round;
// then six workers on a team of two repositories with a cap of 2.
func testCapsRace(t *testing.T, s store.Store) {
	ctx := context.Background()
	const api, web = "forgejo/acme/api", "forgejo/acme/web"

	race := func(workers int, caps store.Caps) []*store.Session {
		t.Helper()
		var (
			wg    sync.WaitGroup
			mu    sync.Mutex
			got   []*store.Session
			start = make(chan struct{})
		)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				ses, err := s.ClaimWithin(ctx, "w"+string(rune('a'+i)), time.Minute, caps)
				assert.NoError(t, err)
				if ses != nil {
					mu.Lock()
					got = append(got, ses)
					mu.Unlock()
				}
			}(i)
		}
		close(start)
		wg.Wait()
		return got
	}

	// finish ends what the race started and what it left queued, so the
	// next round starts from an empty queue.
	finish := func(got []*store.Session) {
		t.Helper()
		for _, ses := range got {
			require.NoError(t, s.Release(ctx, ses.ID, ses.LockedBy, store.SessionSucceeded, time.Time{}))
		}
		for {
			ses := claimWithin(t, s, "w-drain", store.Caps{})
			if ses == nil {
				return
			}
			require.NoError(t, s.Release(ctx, ses.ID, "w-drain", store.SessionSucceeded, time.Time{}))
		}
	}

	for round := 0; round < 25; round++ {
		enqueue(t, s, reqIn(api, store.KindManual, "one"))
		enqueue(t, s, reqIn(api, store.KindManual, "two"))
		got := race(2, store.Caps{Repos: map[string]int{api: 1}})
		require.Len(t, got, 1, "round %d: two workers, a cap of 1: exactly one session starts", round)
		finish(got)
	}

	team := store.Caps{Teams: map[string]int{"platform": 2}, TeamOf: map[string]string{api: "platform", web: "platform"}}
	for round := 0; round < 10; round++ {
		for i := 0; i < 3; i++ {
			enqueue(t, s, reqIn(api, store.KindManual, "api"))
			enqueue(t, s, reqIn(web, store.KindManual, "web"))
		}
		got := race(6, team)
		require.Len(t, got, 2, "round %d: six workers, a team cap of 2: exactly two sessions start", round)
		running, err := s.ListSessions(ctx, store.SessionFilter{Status: store.SessionRunning, Limit: 100})
		require.NoError(t, err)
		require.Len(t, running, 2)
		finish(got)
	}

	bo := store.Caps{People: map[string]int{"bo@acme.test": 1}}
	for round := 0; round < 25; round++ {
		enqueue(t, s, reqBy(api, "bo@acme.test", "bo api"))
		enqueue(t, s, reqBy(web, "bo@acme.test", "bo web"))
		got := race(2, bo)
		require.Len(t, got, 1, "round %d: two workers, one person capped at 1 on two repositories: exactly one session starts", round)
		finish(got)
	}

	everyone := store.Caps{PersonDefault: 1}
	for round := 0; round < 10; round++ {
		for _, p := range []string{"ana@acme.test", "bo@acme.test"} {
			enqueue(t, s, reqBy(api, p, "one"))
			enqueue(t, s, reqBy(web, p, "two"))
		}
		got := race(4, everyone)
		require.Len(t, got, 2, "round %d: four workers, everyone capped at 1: one session per person starts", round)
		assert.NotEqual(t, got[0].Person, got[1].Person, "round %d", round)
		finish(got)
	}
}

// testSpendByRepo: model cost is summed per repository of the session, over
// the window the step started in.
func testSpendByRepo(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now().UTC()
	api := enqueue(t, s, reqIn("forgejo/acme/api", store.KindManual, "api"))
	web := enqueue(t, s, reqIn("forgejo/acme/web", store.KindManual, "web"))
	chat := enqueue(t, s, reqIn("", store.KindChat, "no repository"))
	step := func(ses *store.Session, at time.Time, cost float64) {
		t.Helper()
		st := &store.Step{SessionID: ses.ID, Kind: store.StepModel, Name: "m", Status: "running", StartedAt: at}
		require.NoError(t, s.AppendStep(ctx, st))
		st.Status, st.CostUSD, st.EndedAt = "ok", cost, at.Add(time.Second)
		require.NoError(t, s.UpdateStep(ctx, st))
	}
	step(api, now.Add(-2*time.Hour), 1.5)
	step(api, now.Add(-30*time.Hour), 4)
	step(web, now.Add(-time.Hour), 0.25)
	step(web, now.Add(-time.Minute), 0) // unpriced
	step(chat, now.Add(-time.Minute), 2)

	day, err := s.SpendByRepo(ctx, now.Add(-24*time.Hour), time.Time{})
	require.NoError(t, err)
	assert.InDelta(t, 1.5, day["forgejo/acme/api"], 1e-9)
	assert.InDelta(t, 0.25, day["forgejo/acme/web"], 1e-9)
	assert.InDelta(t, 2, day[""], 1e-9, "a session without a repository is summed under \"\"")

	older, err := s.SpendByRepo(ctx, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"forgejo/acme/api": 4}, older, "to is exclusive, from inclusive")

	total, err := s.SpendSince(ctx, now.Add(-48*time.Hour))
	require.NoError(t, err)
	assert.InDelta(t, 7.75, total, 1e-9, "the same steps SpendSince sums")

	none, err := s.SpendByRepo(ctx, now.Add(time.Hour), time.Time{})
	require.NoError(t, err)
	assert.Empty(t, none)
}

// testSpendBySkillAndPerson: a skill's spend is the cost of the calls named
// for it, outside dry runs; a person's is every call of their sessions.
func testSpendBySkillAndPerson(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now().UTC()
	bo := enqueue(t, s, reqBy("forgejo/acme/api", "bo@acme.test", "bo"))
	ci := enqueue(t, s, reqBy("forgejo/acme/web", "token:ci", "ci"))
	dry := reqBy("forgejo/acme/api", "bo@acme.test", "dry run")
	dry.DryRun = true
	dryRun := enqueue(t, s, dry)
	event := enqueue(t, s, reqBy("forgejo/acme/api", "", "issue opened"))
	step := func(ses *store.Session, name string, at time.Time, cost float64) {
		t.Helper()
		st := &store.Step{SessionID: ses.ID, Kind: store.StepModel, Name: name, Status: "running", StartedAt: at}
		require.NoError(t, s.AppendStep(ctx, st))
		st.Status, st.CostUSD, st.EndedAt = "ok", cost, at.Add(time.Second)
		require.NoError(t, s.UpdateStep(ctx, st))
	}
	step(bo, "subagent:fix-bug", now.Add(-time.Hour), 1)
	step(bo, "judge:fix-bug", now.Add(-time.Hour), 0.25)
	step(bo, "orchestrator", now.Add(-time.Hour), 2)
	step(ci, "plan:build-feature", now.Add(-2*time.Hour), 0.5)
	step(ci, "subagent:fix-bug", now.Add(-30*time.Hour), 4)
	step(dryRun, "subagent:fix-bug", now.Add(-time.Hour), 8)
	step(event, "subagent:triage", now.Add(-time.Hour), 3)

	skills, err := s.SpendBySkill(ctx, now.Add(-24*time.Hour), time.Time{})
	require.NoError(t, err)
	assert.InDeltaMapValues(t, map[string]float64{"fix-bug": 1.25, "build-feature": 0.5, "triage": 3}, skills, 1e-9,
		"subagent, judge and plan calls count; the orchestrator's do not; a dry run does not")
	people, err := s.SpendByPerson(ctx, now.Add(-24*time.Hour), time.Time{})
	require.NoError(t, err)
	assert.InDeltaMapValues(t, map[string]float64{"bo@acme.test": 3.25 + 8, "token:ci": 0.5}, people, 1e-9,
		"every call counts for a person, a dry run's too; a session without a person counts for no one")

	older, err := s.SpendBySkill(ctx, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"fix-bug": 4}, older, "to is exclusive, from inclusive")
	olderPeople, err := s.SpendByPerson(ctx, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"token:ci": 4}, olderPeople)

	assert.Equal(t, "fix-bug", store.SkillOfPurpose("judge:fix-bug"))
	assert.Equal(t, "fix-bug", store.SkillOfPurpose("subagent:fix-bug"))
	assert.Equal(t, "build-feature", store.SkillOfPurpose("plan:build-feature"))
	assert.Empty(t, store.SkillOfPurpose("orchestrator"))
	assert.Empty(t, store.SkillOfPurpose("risk"))
	assert.Empty(t, store.SkillOfPurpose("lessons"))
	assert.Empty(t, store.SkillOfPurpose("subagent:"))
}

// testClaimCancelled: a claim on a context that has ended answers its error
// and claims nothing, with caps or without, so a worker that is shutting
// down cannot take a session back.
func testClaimCancelled(t *testing.T, s store.Store) {
	enqueue(t, s, reqIn("forgejo/acme/api", store.KindManual, "one"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, caps := range []store.Caps{{}, {Repos: map[string]int{"forgejo/acme/web": 1}}} {
		ses, err := s.ClaimWithin(ctx, "w1", time.Minute, caps)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, ses)
	}
	ses, err := s.Claim(ctx, "w1", time.Minute)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, ses)
	require.NotNil(t, claimWithin(t, s, "w1", store.Caps{}), "the session is still queued")
}
