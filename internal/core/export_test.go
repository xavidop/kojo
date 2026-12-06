package core

import (
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// ActionOf exposes a decision's action to the tests of package core_test.
func ActionOf(d decision) string { return d.Action }

// PolicyFor exposes the sandbox policy the core builds for a skill of a
// session cloned from cloneURL.
func PolicyFor(repoID, cloneURL string, sk *skills.Skill) sandbox.Policy {
	r := &run{ses: &store.Session{Repo: repoID}, st: &state{CloneURL: cloneURL}}
	return r.policyFor(sk)
}

// SetHeartbeat makes e renew its sessions' locks, and look for their
// cancellation, every d instead of every lease/4.
func SetHeartbeat(e *Engine, d time.Duration) { e.heartbeat = d }
