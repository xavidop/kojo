package core

import (
	"context"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// WithLinked exposes the mark the core puts on the context while it clones
// a linked repository.
func WithLinked(ctx context.Context, name string) context.Context {
	return withLinked(ctx, name)
}

// ChangedFile is one changed file of a test change.
type ChangedFile struct {
	Path, Status   string
	Added, Removed int
}

// LinkedChange is a linked repository's part of a test change.
type LinkedChange struct {
	Name, Repo string
	Writable   bool
	Files      []ChangedFile
}

func testParts(own []ChangedFile, linked []LinkedChange) []repoChange {
	diff := func(files []ChangedFile) *diffInfo {
		d := &diffInfo{}
		for _, f := range files {
			d.Files = append(d.Files, change(f))
			d.Added += f.Added
			d.Removed += f.Removed
		}
		return d
	}
	var parts []repoChange
	if own != nil {
		parts = append(parts, repoChange{diff: diff(own)})
	}
	for _, l := range linked {
		lr := &linkedRepo{Name: l.Name, Repo: l.Repo, Writable: l.Writable, BaseSHA: "base"}
		if !l.Writable {
			lr.ReadOnly = "the requester may not change it"
		}
		parts = append(parts, repoChange{linked: lr, diff: diff(l.Files)})
	}
	return parts
}

// ConstraintFailures runs the goal critic's constraints over a change
// across repositories and returns what it found unmet.
func ConstraintFailures(c skills.Constraints, own []ChangedFile, linked []LinkedChange, values map[string]string) []string {
	v := &verdict{Passed: true}
	checkConstraints(v, c, testParts(own, linked), values)
	return v.Failures
}

// RiskAcross scores a change across repositories.
func RiskAcross(p config.MergePolicy, own []ChangedFile, linked []LinkedChange, passed bool) *store.Risk {
	return assessRisk(p, testParts(own, linked), passed)
}

// DecideAcross applies the merge policy to a change across repositories, as
// finalize does, and returns the action and its reason.
func DecideAcross(p config.MergePolicy, own []ChangedFile, linked []LinkedChange, passed, chat bool, prot *forge.Protection) (string, string) {
	parts := testParts(own, linked)
	p.ApplyDefaults()
	d := capForSet(parts, Decide(p, assessRisk(p, parts, passed), passed, chat, prot))
	return d.Action, d.Reason
}
