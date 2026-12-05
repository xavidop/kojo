// Package factory builds and edits the files a repository keeps in
// .factory/: the builder `kojo config export --factory` and the Move to the
// repository use, and the editor that changes one setting of factory.yaml
// or schedules.yaml keeping everything else as people wrote it.
package factory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// The two files of .factory/ that hold repository settings, by their path
// in the repository.
const (
	FactoryPath   = skills.FactoryDir + "/factory.yaml"
	SchedulesPath = skills.FactoryDir + "/schedules.yaml"
)

// File is one file of .factory/, by its path relative to the .factory
// directory.
type File struct {
	Path string
	Data []byte
	// Object is the config object the file comes from, for errors.
	Object string
}

// Plan turns the objects of scope into files, and lists the objects of the
// scope that stay in the dashboard and anything worth saying about what was
// left out.
func Plan(doc *config.Export, scope string) (files []File, kept, notes []string, err error) {
	found := false
	for _, o := range doc.Objects {
		if o.Scope != scope {
			continue
		}
		found = true
		name, isSkill := strings.CutPrefix(o.Object, config.ObjSkillPrefix)
		switch {
		case isSkill:
			var sk config.SkillFiles
			if err := DecodeContent(o, &sk); err != nil {
				return nil, nil, nil, err
			}
			if sk.Deleted {
				continue
			}
			if !safeSegment(name) {
				return nil, nil, nil, fmt.Errorf("%s: the skill name is not a single path segment", o.Object)
			}
			for _, rel := range slices.Sorted(maps.Keys(sk.Files)) {
				if !safeRelPath(rel) {
					return nil, nil, nil, fmt.Errorf("%s: file %q would not land inside the skill's directory", o.Object, rel)
				}
				files = append(files, File{Path: "skills/" + name + "/" + rel, Data: []byte(sk.Files[rel]), Object: o.Object})
			}
		case o.Object == config.ObjMergePolicy && scope != store.ScopeOrg:
			var mp config.MergePolicy
			if err := DecodeContent(o, &mp); err != nil {
				return nil, nil, nil, err
			}
			if mp.Inherit {
				continue
			}
			if mp.TriggerPermission != "" {
				if org := OrgTriggerPermission(doc); mp.TriggerPermission != org {
					notes = append(notes, fmt.Sprintf("Note: trigger_permission %s is not written: .factory/factory.yaml cannot set it. Once kōjō reads factory.yaml, this repository takes the org's (%s).", mp.TriggerPermission, org))
				}
			}
			pn, err := policyNode(mp)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s: %v", o.Object, err)
			}
			data, err := MarshalYAML(&yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Value: "merge_policy"}, pn,
			}})
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s: %v", o.Object, err)
			}
			files = append(files, File{Path: "factory.yaml", Data: data, Object: o.Object})
		case o.Object == config.ObjSchedules && scope != store.ScopeOrg:
			var s config.Schedules
			if err := DecodeContent(o, &s); err != nil {
				return nil, nil, nil, err
			}
			if len(s.Schedules) == 0 {
				continue
			}
			data, err := MarshalYAML(s)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s: %v", o.Object, err)
			}
			files = append(files, File{Path: "schedules.yaml", Data: data, Object: o.Object})
		default:
			kept = append(kept, o.Object)
		}
	}
	if !found {
		return nil, nil, nil, fmt.Errorf("the export has no object in scope %q (scopes in it: %s)", scope, strings.Join(exportScopes(doc), ", "))
	}
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	// A file whose path is another's directory could not both be written.
	paths := map[string]bool{}
	for _, f := range files {
		paths[f.Path] = true
	}
	for _, f := range files {
		for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
			if paths[dir] {
				return nil, nil, nil, fmt.Errorf("%s: %s is both a file and a directory", f.Object, dir)
			}
		}
	}
	slices.Sort(kept)
	return files, kept, notes, nil
}

// MarshalYAML writes v as YAML indented by two spaces, as the .factory/
// examples in the docs are.
func MarshalYAML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecodeContent reads an export object's content into v, through JSON: the
// form the config types are stored and validated in.
func DecodeContent(o config.ExportObject, v any) error {
	b, err := json.Marshal(o.Content)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		return fmt.Errorf("%s/%s: %v", o.Scope, o.Object, err)
	}
	return nil
}

// OrgTriggerPermission is the org's trigger_permission in the export, or
// the default.
func OrgTriggerPermission(doc *config.Export) string {
	mp := config.MergePolicy{}
	for _, o := range doc.Objects {
		if o.Scope == store.ScopeOrg && o.Object == config.ObjMergePolicy {
			_ = DecodeContent(o, &mp)
		}
	}
	mp.ApplyDefaults()
	return mp.TriggerPermission
}

func exportScopes(doc *config.Export) []string {
	var out []string
	for _, o := range doc.Objects {
		if !slices.Contains(out, o.Scope) {
			out = append(out, o.Scope)
		}
	}
	slices.Sort(out)
	return out
}

// safeSegment reports whether name is one plain path segment.
func safeSegment(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
}

// safeRelPath reports whether p is a clean relative path that stays where it
// is joined: no absolute path, no backslash, no empty, "." or ".." segment.
func safeRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || path.Clean(p) != p {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if !safeSegment(seg) {
			return false
		}
	}
	return true
}
