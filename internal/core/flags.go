package core

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// Knowledge flags (flag_knowledge): an agent at work records that some
// knowledge was missing, wrong or outdated. A flag is a note for the people
// and the curator who keep the team's knowledge; it changes nothing in the
// session that raised it.

// maxFlagsPerRun bounds the flags of one skill run: all its attempts, on
// kōjō's agent and on a CLI through the bridge. The planner of a skill has an
// agent of its own, so its run has 5 of its own besides. maxFlagsPerSession
// bounds the whole session's.
const maxFlagsPerRun, maxFlagsPerSession = 5, 20

// The limits of a flag's arguments, in characters.
const (
	maxFlagSubject    = 200
	maxFlagWhat       = 600
	maxFlagCorrection = 1000
	maxFlagHowKnown   = 300
)

// flagTarget is the audit target of the orchestrator's flags.
const flagTarget = "orchestrator"

// noSkillNamed answers an orchestrator's flag about a skill whose subject
// names no skill of the session.
const noSkillNamed = "nothing was recorded: a flag about a skill names the skill in subject, as you name it to delegate"

// flagsOffered reports whether a subagent of sk, or with a nil sk the
// orchestrator, is given flag_knowledge. A flag is shown to every viewer and
// feeds team memory, so only trusted work that is real and not confidential
// raises one: not an untrusted request, a dry run (fixture evals, skill
// tests), a history eval, a confidential request or skill, a session in
// which a confidential skill has run (r.confidential, what the outward
// channels go by), or kōjō's own feedback, improve and curate sessions.
// settings/knowledge.flags: false withholds it everywhere. A run without a
// checkpoint has nowhere to keep the session's bound, and gets none.
//
// It also runs on the bridge's goroutine, for a CLI's call: nothing it reads
// (the request, the skills, the session's results, settings) is written by
// the run's goroutine while a CLI runs.
func (r *run) flagsOffered(sk *skills.Skill) bool {
	req := r.ses.Request
	if !req.Actor.Trusted || req.DryRun || r.historyOf() != nil || req.Confidential {
		return false
	}
	if (sk != nil && sk.Confidential) || r.st == nil || r.confidential() {
		return false
	}
	switch req.Kind {
	case store.KindFeedback, store.KindImprove, store.KindCurate:
		return false
	}
	// An engine built without a configuration (tests) has the object's
	// default.
	return r.e.Config == nil || r.e.Config.Knowledge("").FlagsOn()
}

// flagToolDef is flag_knowledge as a model is offered it.
func flagToolDef() models.ToolDef {
	info, _ := skills.ToolByName(skills.ToolFlagKnowledge)
	return models.ToolDef{Name: info.Name, Description: info.Description, Schema: toolSchemas[skills.ToolFlagKnowledge]}
}

// flagCaller says who raised a flag: the skill (empty for the
// orchestrator), the engine it ran on (empty for kōjō's agent), the step of
// the call, and the count of the flags of its run (nil for the
// orchestrator, which only the session's bound holds).
//
// pending is set for a CLI's call through the bridge, which runs on the
// bridge's goroutine while the run's own goroutine reads and writes the
// session's state: the flag's key waits there, and cliRun.finish merges it
// into the checkpoint once the bridge has closed. Nil: the key goes into
// the checkpoint at once.
type flagCaller struct {
	skill, engine, step string
	made                *int
	pending             *[]string
}

type flagArgs struct {
	Kind       string `json:"kind"`
	About      string `json:"about"`
	Subject    string `json:"subject"`
	What       string `json:"what"`
	Correction string `json:"correction"`
	HowKnown   string `json:"how_known"`
}

// flagKnowledge records one flag. An argument that is not one of its values
// or is over its limit is an error for the model and records nothing; so is
// a flag past the bounds, one the session already made, or the
// orchestrator's flag about a skill that names none of the session's,
// answered with flagged false. The flag's text goes into the flag alone:
// the audit entry and the metric carry its kind and what it is about.
func (r *run) flagKnowledge(ctx context.Context, by flagCaller, input json.RawMessage) (any, error) {
	var in flagArgs
	if len(input) > 0 {
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	if !slices.Contains(store.FlagKinds, in.Kind) {
		return nil, fmt.Errorf("kind must be one of %s", strings.Join(store.FlagKinds, ", "))
	}
	if !slices.Contains(store.FlagAbouts, in.About) {
		return nil, fmt.Errorf("about must be one of %s", strings.Join(store.FlagAbouts, ", "))
	}
	what, correction, howKnown := strings.TrimSpace(in.What), strings.TrimSpace(in.Correction), strings.TrimSpace(in.HowKnown)
	if what == "" {
		return nil, errors.New("what is required: what you looked for and did not find, or what is wrong")
	}
	for _, arg := range []struct {
		name, value string
		limit       int
	}{
		{"subject", in.Subject, maxFlagSubject},
		{"what", what, maxFlagWhat},
		{"correction", correction, maxFlagCorrection},
		{"how_known", howKnown, maxFlagHowKnown},
	} {
		if n := utf8.RuneCountInString(arg.value); n > arg.limit {
			return nil, fmt.Errorf("%s is %d characters: at most %d", arg.name, n, arg.limit)
		}
	}
	subject := plainLine(in.Subject, maxFlagSubject)

	// A flag about a skill is that skill's: the caller's own, or, for the
	// orchestrator, which has none, the skill of the session its subject
	// names. One that names none records nothing and counts against no
	// bound.
	skill := by.skill
	var sk *skills.Skill
	if skill != "" && r.set != nil {
		sk = r.set.Skills[skill]
	}
	if in.About == store.FlagAboutSkill && skill == "" {
		if r.set != nil {
			sk = r.set.Skills[subject]
		}
		if sk == nil {
			return map[string]any{"flagged": false, "note": noSkillNamed}, nil
		}
		skill = sk.Name
	}

	// The session's keys so far: the checkpoint's, which nothing writes
	// while a CLI runs, and the run's own through the bridge.
	var pending []string
	if by.pending != nil {
		pending = *by.pending
	}
	if (by.made != nil && *by.made >= maxFlagsPerRun) || len(r.st.FlagKeys)+len(pending) >= maxFlagsPerSession {
		return map[string]any{"flagged": false, "note": "enough flags for this run"}, nil
	}
	key := flagKey(in.About, subject, what)
	if slices.Contains(r.st.FlagKeys, key) || slices.Contains(pending, key) {
		return map[string]any{"flagged": false, "note": "already flagged in this session"}, nil
	}

	req := r.ses.Request
	fl := &store.Flag{Repo: r.ses.Repo, Skill: skill, SessionID: r.ses.ID, StepID: by.step, RequestKind: req.Kind,
		Engine: cmp.Or(by.engine, config.EngineKojo), Status: store.FlagOpen, Scope: r.flagScope(ctx, sk, in.About, subject),
		Kind: in.Kind, About: in.About, Subject: subject, What: what, Correction: correction, HowKnown: howKnown}
	if err := r.e.Store.AddFlag(context.WithoutCancel(ctx), fl); err != nil {
		r.log.Error("record a knowledge flag", "skill", skill, "err", err)
		return nil, errors.New("the flag could not be recorded")
	}
	r.audit(ctx, "knowledge.flag", cmp.Or(skill, flagTarget), map[string]any{"kind": fl.Kind, "about": fl.About, "subject": fl.Subject})
	r.e.Metrics.flagRaised(fl.About, fl.Kind)
	if by.made != nil {
		*by.made++
	}
	if by.pending != nil {
		// Through the bridge: nothing of the session's state is written
		// here (cliRun.finish).
		*by.pending = append(*by.pending, key)
		return map[string]any{"flagged": true}, nil
	}
	// The keys are checkpointed, so a restart keeps both bounds and a
	// call run again after one is not recorded twice.
	r.st.FlagKeys = append(r.st.FlagKeys, key)
	r.save(ctx)
	return map[string]any{"flagged": true}, nil
}

// flagKey is what makes two flags of a session the same: what they are
// about, their subject and their what without case, spacing or punctuation.
// The checkpoint keeps its hash, not the flag's text.
func flagKey(about, subject, what string) string {
	sum := sha256.Sum256([]byte(about + "\x00" + subject + "\x00" + normalizeLesson(what)))
	return hex.EncodeToString(sum[:16])
}

// flagScope is whose flag it is: the scope of what it names. A live team
// memory of the organization, or a source the organization notes and the
// repository does not, is the organization's; a skill is the scope it
// resolves in; a session without a repository has only the organization.
// Everything else, a subject that names nothing the session can see
// included, is the session's repository's.
func (r *run) flagScope(ctx context.Context, sk *skills.Skill, about, subject string) string {
	repo := r.ses.Repo
	if repo == "" {
		return store.ScopeOrg
	}
	own := store.RepoScope(repo)
	switch about {
	case store.FlagAboutMemory:
		if subject == "" {
			return own
		}
		m, err := r.e.Store.GetMemory(ctx, subject)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			r.log.Warn("read the memory a flag names", "err", err)
		}
		if err == nil && m.Person == "" && m.Repo == "" && !m.Retired() {
			return store.ScopeOrg
		}
	case store.FlagAboutSource:
		if subject == "" {
			return own
		}
		if r.notes(ctx, "", subject) && !r.notes(ctx, repo, subject) {
			return store.ScopeOrg
		}
	case store.FlagAboutSkill:
		if sk != nil && sk.Layer != skills.LayerRepo {
			return store.ScopeOrg
		}
	}
	return own
}

// notes reports whether the scope of repo (the organization's for an empty
// one) has a live note on server. A failed read counts as none.
func (r *run) notes(ctx context.Context, repo, server string) bool {
	f := store.SourceNotes(repo)
	f.Server, f.Limit = server, 1
	list, err := r.e.Store.ListMemory(ctx, f)
	if err != nil {
		r.log.Warn("read the source notes of a flag's scope", "err", err)
	}
	return len(list) > 0
}
