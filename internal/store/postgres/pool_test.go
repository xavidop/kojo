//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// At the smallest pool Open accepts, with the config watcher's LISTEN held
// and the scheduler's lead taken, the lead's holder still gets a connection
// for its calls: every other caller that would hold a connection while it
// needs another (a second lead, a campaign update, a login update) stands
// aside or waits until the lead is released. Every call here has a short
// deadline, so a pool that runs dry fails the test instead of hanging it.
func TestTheSmallestPoolLeavesALeadRoomForItsCalls(t *testing.T) {
	s, _ := openTwo(t, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &store.Campaign{Title: "waits for the lead", Status: store.CampaignRunning}
	require.NoError(t, s.CreateCampaign(ctx, c))
	_, err := s.WatchConfig(ctx)
	require.NoError(t, err)

	release, ok, err := s.TryLead(ctx, "scheduler")
	require.NoError(t, err)
	require.True(t, ok)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	short := func(d time.Duration) context.Context {
		sctx, cancel := context.WithTimeout(ctx, d)
		t.Cleanup(cancel)
		return sctx
	}

	release2, ok, err := s.TryLead(short(3*time.Second), "improve")
	require.NoError(t, err)
	if ok {
		defer release2()
	}
	assert.False(t, ok, "a second lead finds no room and is not the leader this tick")

	_, err = s.GetScheduleState(short(3*time.Second), "nothing")
	require.ErrorIs(t, err, store.ErrNotFound, "the lead's holder gets a connection for its call")

	ran := false
	_, err = s.TryUpdateCampaign(short(3*time.Second), c.ID, func(*store.Campaign) error {
		ran = true
		return nil
	})
	require.ErrorIs(t, err, store.ErrLocked, "a try finds no room and answers as for a held row")
	assert.False(t, ran)
	_, err = s.UpdateCampaign(short(300*time.Millisecond), c.ID, func(*store.Campaign) error { return nil })
	require.ErrorIs(t, err, context.DeadlineExceeded, "a campaign update waits for room")
	_, err = s.UpdateMCPLogin(short(300*time.Millisecond), "org", "linear", func(*store.MCPLogin) error { return nil })
	require.ErrorIs(t, err, context.DeadlineExceeded, "a login update waits for room")

	release()
	released = true
	_, err = s.UpdateCampaign(short(3*time.Second), c.ID, func(c *store.Campaign) error {
		_, err := s.ListSessions(short(3*time.Second), store.SessionFilter{Limit: 1})
		return err
	})
	require.NoError(t, err, "once the lead is released a campaign update runs, and its call gets a connection")
	_, err = s.UpdateMCPLogin(short(3*time.Second), "org", "linear", func(*store.MCPLogin) error {
		_, err := s.ListSessions(short(3*time.Second), store.SessionFilter{Limit: 1})
		return err
	})
	require.NoError(t, err)
}

// Leads, campaign updates and login updates together never hold more than
// the pool's size minus two connections (the config watcher's, and one free
// for their calls), and login updates at most half of that. Each holds its
// place while it makes a store call, so a budget that let them take every
// connection would leave their calls waiting until the deadline.
func TestHoldersNeverExceedTheirBudget(t *testing.T) {
	const pool, n = 6, 8
	s, _ := openTwo(t, pool)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := s.WatchConfig(ctx)
	require.NoError(t, err)
	ids := make([]string, n)
	for i := range ids {
		c := &store.Campaign{Title: fmt.Sprintf("c%d", i), Status: store.CampaignRunning}
		require.NoError(t, s.CreateCampaign(ctx, c))
		ids[i] = c.ID
	}

	var holding, most, logins, mostLogins atomic.Int32
	raise := func(v *atomic.Int32, by int32) {
		for {
			m := v.Load()
			if by <= m || v.CompareAndSwap(m, by) {
				return
			}
		}
	}
	work := func(login bool) error {
		raise(&most, holding.Add(1))
		defer holding.Add(-1)
		if login {
			raise(&mostLogins, logins.Add(1))
			defer logins.Add(-1)
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := s.ListSessions(cctx, store.SessionFilter{Limit: 1}); err != nil {
			return err
		}
		time.Sleep(50 * time.Millisecond)
		return nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 3*n)
	for i := 0; i < n; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, err := s.UpdateCampaign(ctx, ids[i], func(*store.Campaign) error { return work(false) })
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := s.UpdateMCPLogin(ctx, "org", fmt.Sprintf("server%d", i), func(*store.MCPLogin) error { return work(true) })
			errs <- err
		}()
		go func() {
			defer wg.Done()
			for {
				release, ok, err := s.TryLead(ctx, fmt.Sprintf("lead%d", i))
				if err != nil {
					errs <- err
					return
				}
				if ok {
					err := work(false)
					release()
					errs <- err
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.LessOrEqual(t, most.Load(), int32(pool-2), "the holders' budget")
	assert.LessOrEqual(t, mostLogins.Load(), int32((pool-2)/2), "login updates take at most half of it")
	assert.Positive(t, mostLogins.Load())
}

// With 4 connections, what pgx's default gives a host with 4 CPUs or fewer,
// the holders' budget is 2 and login updates take at most one of its places:
// while one login's update is inside its function, another login's update
// waits instead of failing, and a campaign update still gets the other
// place. If login updates could take both, the second would hold it and the
// campaign update would wait for a place until its deadline.
func TestAPoolOfFourRunsOneLoginUpdateAtATime(t *testing.T) {
	s, _ := openTwo(t, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := s.WatchConfig(ctx)
	require.NoError(t, err)
	c := &store.Campaign{Title: "has a place", Status: store.CampaignRunning}
	require.NoError(t, s.CreateCampaign(ctx, c))

	inside, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	// Registered after the store's cleanup, so it runs before the store closes.
	t.Cleanup(release)
	first := make(chan error, 1)
	go func() {
		_, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
			close(inside)
			<-gate
			l.Account = "first"
			return nil
		})
		first <- err
	}()
	<-inside

	second := make(chan error, 1)
	go func() {
		_, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "docs", func(l *store.MCPLogin) error {
			l.Account = "second"
			return nil
		})
		second <- err
	}()
	select {
	case err := <-second:
		t.Fatalf("a second login update ran while the first held its place (err %v)", err)
	case <-time.After(500 * time.Millisecond):
	}

	cctx, cancelCampaign := context.WithTimeout(ctx, 5*time.Second)
	defer cancelCampaign()
	_, err = s.UpdateCampaign(cctx, c.ID, func(c *store.Campaign) error {
		c.Title = "updated"
		return nil
	})
	require.NoError(t, err, "a campaign update still gets a place while a login update waits")

	release()
	require.NoError(t, <-first)
	select {
	case err := <-second:
		require.NoError(t, err, "the waiting login update completes once the first is released")
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting login update did not complete after the first was released")
	}
	got, err := s.GetMCPLogin(ctx, store.ScopeOrg, "docs")
	require.NoError(t, err)
	assert.Equal(t, "second", got.Account)
}
