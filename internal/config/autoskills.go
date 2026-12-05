package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"go.yaml.in/yaml/v3"
)

// SkillList is the skill, or the skills, an automatic trigger runs
// (repos.<id>.auto.<event>). It reads a skill name or a list of names; each
// skill starts its own session. Exactly one skill is written as a string,
// so objects saved before lists existed read and export unchanged.
type SkillList []string

// First is the first skill of the list, or "".
func (l SkillList) First() string {
	if len(l) == 0 {
		return ""
	}
	return l[0]
}

// UnmarshalJSON reads a string or an array of strings; null is empty.
func (l *SkillList) UnmarshalJSON(b []byte) error {
	if string(bytes.TrimSpace(b)) == "null" {
		*l = nil
		return nil
	}
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*l = SkillList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("a skill name or a list of skill names")
	}
	*l = many
	return nil
}

// MarshalJSON writes one skill as a string and several as an array.
func (l SkillList) MarshalJSON() ([]byte, error) {
	if len(l) == 1 {
		return json.Marshal(l[0])
	}
	return json.Marshal([]string(l))
}

// UnmarshalYAML reads a string or a sequence of strings.
func (l *SkillList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		var one string
		if err := n.Decode(&one); err != nil {
			return err
		}
		*l = SkillList{one}
		return nil
	case yaml.SequenceNode:
		var many []string
		if err := n.Decode(&many); err != nil {
			return err
		}
		*l = many
		return nil
	}
	return fmt.Errorf("line %d: a skill name or a list of skill names", n.Line)
}

// MarshalYAML writes one skill as a string and several as a sequence.
func (l SkillList) MarshalYAML() (any, error) {
	if len(l) == 1 {
		return l[0], nil
	}
	return []string(l), nil
}

// validate checks an event's list: not empty, no empty name, no name twice.
func (l SkillList) validate(repo, event string) error {
	if len(l) == 0 || slices.Contains(l, "") {
		return fmt.Errorf("repository %s: event %s names no skill", repo, event)
	}
	for i, s := range l {
		if slices.Contains(l[:i], s) {
			return fmt.Errorf("repository %s: event %s lists %s twice", repo, event, s)
		}
	}
	return nil
}
