package core

import (
	"time"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// ActionOf exposes a decision's action to the tests of package core_test.
func ActionOf(d decision) string { return d.Action }

// EngineCredential exposes the reference to an engine's key.
func EngineCredential(cfg config.EngineConfig, ad agents.Adapter) sandbox.CredentialRef {
	return engineCredential(cfg, ad)
}

// PolicyFor exposes the sandbox policy the core builds for a skill of a
// session cloned from cloneURL.
func PolicyFor(repoID, cloneURL string, sk *skills.Skill) sandbox.Policy {
	r := &run{ses: &store.Session{Repo: repoID}, st: &state{CloneURL: cloneURL}}
	return r.policyFor(sk)
}

// SetHeartbeat makes e renew its sessions' locks, and look for their
// cancellation, every d instead of every lease/4.
func SetHeartbeat(e *Engine, d time.Duration) { e.heartbeat = d }

// SourceNotesBlock is what a run offered servers is told about them: the
// organization's notes, the repository's and the repository's note files
// (run.noteFiles), each by server.
func SourceNotesBlock(servers []string, org, repo, files map[string]string) string {
	return sourceNotesBlock(servers, org, repo, files)
}

// SourceNoteBytes bounds one stored note as a skill is given it,
// SourceNoteFileBytes one note file, and SourceNotesBytes all of a run's
// notes together.
const (
	SourceNoteBytes     = sourceNoteBytes
	SourceNoteFileBytes = sourceNoteFileBytes
	SourceNotesBytes    = sourceNotesBytes
)

// The bounds on what a coding-agent CLI's event stream may make of a run
// (agentrun.go).
const (
	StepClip           = stepClip
	AgentNameClip      = agentNameClip
	AgentMaxUnverified = agentMaxUnverified
	AgentEventsPerStep = agentEventsPerStep
	AgentMaxTokens     = agentMaxTokens
)

// CLITools are the tools the bridge never offers a CLI (bridge.go).
var CLITools = cliTools
