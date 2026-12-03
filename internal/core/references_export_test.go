package core

import (
	"context"

	"github.com/xavidop/kojo/internal/sandbox"
)

// ReferenceSpec is a parsed "reference.<name>" input, for the tests of
// package core_test.
type ReferenceSpec struct {
	Repo, Ref, Base string
	PR              int
}

// ParseReference exposes the parser of reference inputs.
func ParseReference(name, spec string) (ReferenceSpec, error) {
	ref, err := parseReference(name, spec)
	return ReferenceSpec{Repo: ref.Repo, Ref: ref.Ref, Base: ref.Base, PR: ref.PR}, err
}

// WithReference exposes the mark the core puts on the context while it
// clones a reference repository.
func WithReference(ctx context.Context, name string) context.Context {
	return withReference(ctx, name)
}

// ReferencePolicy exposes the sandbox policy in force while a reference
// repository is cloned from cloneURL.
func ReferencePolicy(repoID, cloneURL string) sandbox.Policy {
	return referencePolicy(&reference{Name: "source", Repo: repoID, CloneURL: cloneURL})
}
