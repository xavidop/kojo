package core

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

func TestCheckValuesComeFromRequestOrDeclaredOutputs(t *testing.T) {
	r := &run{ses: &store.Session{Request: store.Request{Inputs: map[string]string{
		"DOCS_CHECK_CMD": "sh tools/check_docs.sh", "KOJO_FIXTURE": "x/y"}}},
		set: &skills.Set{Skills: map[string]*skills.Skill{
			"build-feature": {Meta: skills.Meta{Name: "build-feature", Outputs: []string{"TEST_CMD"}}},
			"reproduce-bug": {Meta: skills.Meta{Name: "reproduce-bug", Outputs: []string{"REPRO_CMD"}}}}},
		st: &state{Results: []SkillResult{
			{Skill: "build-feature", Outputs: map[string]string{"TEST_CMD": "make test", "BUILD_CMD": "make", "DOCS_CHECK_CMD": "true"}},
			{Skill: "reproduce-bug", Outputs: map[string]string{"REPRO_CMD": "sh t.sh"}}}}}
	got := r.checkValues(nil)
	assert.Equal(t, map[string]string{"DOCS_CHECK_CMD": "sh tools/check_docs.sh", "TEST_CMD": "make test", "REPRO_CMD": "sh t.sh"}, got,
		"an undeclared value of an earlier skill never reaches a later check")

	got = r.checkValues(map[string]string{"TEST_CMD": "go test ./..."})
	assert.Equal(t, "go test ./...", got["TEST_CMD"], "the inputs given to the run come last")
}
