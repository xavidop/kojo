package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// factoryFile is one file `kojo config export --factory` writes, by its path
// relative to the .factory directory.
type factoryFile struct {
	Path string
	Data []byte
	// Object is the config object the file comes from, for errors.
	Object string
	state  string // written, unchanged or replaced
}

// checkFactoryScope accepts org or repo:<forge/owner/name>.
func checkFactoryScope(scope string) error {
	if scope == store.ScopeOrg {
		return nil
	}
	repo, ok := strings.CutPrefix(scope, "repo:")
	if !ok {
		return usage("--scope is org or repo:<forge/owner/name>, not %q", scope)
	}
	if _, err := skills.ParseRepoID(repo); err != nil {
		return usage("--scope: %v", err)
	}
	return nil
}

// exportFactory reads an export document (GET /config/export) and writes
// one scope of it with writeFactory.
func exportFactory(raw []byte, scope, dir string, force bool, w io.Writer) error {
	var doc config.Export
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return failed("read the export: %v", err)
	}
	return writeFactory(&doc, scope, dir, force, w)
}

// writeFactory writes the objects of one scope of an export as the
// .factory/ files kōjō reads (skills/<name>/<file>, and for a repository
// factory.yaml and schedules.yaml) into dir, then says what it did, what
// stays in the dashboard and what to do next. Every file is planned and
// checked before the first is written, so a refusal writes nothing. A file
// that exists with other bytes is a refusal unless force is set.
func writeFactory(doc *config.Export, scope, dir string, force bool, w io.Writer) error {
	files, kept, notes, err := planFactory(doc, scope)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return failed("%v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return failed("%v", err)
	}
	defer func() { _ = root.Close() }()

	var changed []string
	for i := range files {
		f := &files[i]
		old, err := root.ReadFile(f.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			f.state = "written"
		case err != nil:
			return failed("%s: %v", f.Path, err)
		case bytes.Equal(old, f.Data):
			f.state = "unchanged"
		default:
			f.state = "replaced"
			changed = append(changed, f.Path)
		}
	}
	if len(changed) > 0 && !force {
		return failed("these files in %s differ from the export, so nothing was written (--force replaces them):\n  %s", dir, strings.Join(changed, "\n  "))
	}

	for _, f := range files {
		if f.state == "unchanged" {
			continue
		}
		if err := root.MkdirAll(path.Dir(f.Path), 0o755); err != nil {
			return failed("%v", err)
		}
		perm := os.FileMode(0o644)
		if bytes.HasPrefix(f.Data, []byte("#!")) {
			perm = 0o755
		}
		if err := root.WriteFile(f.Path, f.Data, perm); err != nil {
			return failed("%v", err)
		}
		// WriteFile keeps the mode of a file it replaces, and the umask
		// narrows a new one.
		if err := root.Chmod(f.Path, perm); err != nil {
			return failed("%v", err)
		}
	}

	for _, f := range files {
		row(w, "%-10s %s\n", f.state, f.Path)
	}
	if len(files) == 0 {
		row(w, "nothing to write: %s has no skill, merge policy or schedule that .factory/ holds\n", scope)
	}
	if len(kept) > 0 {
		row(w, "\nStays in the dashboard (scope %s): %s\n", scope, strings.Join(kept, ", "))
	}
	for _, n := range notes {
		row(w, "\n%s\n", n)
	}
	row(w, "\n%s", factoryNextSteps(doc, scope, files))
	return nil
}

// planFactory turns the objects of scope into files, and lists the objects
// of the scope that stay in the dashboard and anything worth saying about
// what was left out.
func planFactory(doc *config.Export, scope string) (files []factoryFile, kept, notes []string, err error) {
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
			if err := decodeContent(o, &sk); err != nil {
				return nil, nil, nil, err
			}
			if sk.Deleted {
				continue
			}
			if !safeSegment(name) {
				return nil, nil, nil, failed("%s: the skill name is not a single path segment", o.Object)
			}
			for _, rel := range slices.Sorted(maps.Keys(sk.Files)) {
				if !safeRelPath(rel) {
					return nil, nil, nil, failed("%s: file %q would not land inside the skill's directory", o.Object, rel)
				}
				files = append(files, factoryFile{Path: "skills/" + name + "/" + rel, Data: []byte(sk.Files[rel]), Object: o.Object})
			}
		case o.Object == config.ObjMergePolicy && scope != store.ScopeOrg:
			var mp config.MergePolicy
			if err := decodeContent(o, &mp); err != nil {
				return nil, nil, nil, err
			}
			if mp.Inherit {
				continue
			}
			if mp.TriggerPermission != "" {
				if org := orgTriggerPermission(doc); mp.TriggerPermission != org {
					notes = append(notes, fmt.Sprintf("Note: trigger_permission %s is not written: .factory/factory.yaml cannot set it. Once kōjō reads factory.yaml, this repository takes the org's (%s).", mp.TriggerPermission, org))
				}
			}
			mp.TriggerPermission, mp.Inherit = "", false
			data, err := marshalYAML(skills.FactoryFile{MergePolicy: &mp})
			if err != nil {
				return nil, nil, nil, failed("%s: %v", o.Object, err)
			}
			files = append(files, factoryFile{Path: "factory.yaml", Data: data, Object: o.Object})
		case o.Object == config.ObjSchedules && scope != store.ScopeOrg:
			var s config.Schedules
			if err := decodeContent(o, &s); err != nil {
				return nil, nil, nil, err
			}
			if len(s.Schedules) == 0 {
				continue
			}
			data, err := marshalYAML(s)
			if err != nil {
				return nil, nil, nil, failed("%s: %v", o.Object, err)
			}
			files = append(files, factoryFile{Path: "schedules.yaml", Data: data, Object: o.Object})
		default:
			kept = append(kept, o.Object)
		}
	}
	if !found {
		return nil, nil, nil, failed("the export has no object in scope %q (scopes in it: %s)", scope, strings.Join(exportScopes(doc), ", "))
	}
	slices.SortFunc(files, func(a, b factoryFile) int { return strings.Compare(a.Path, b.Path) })
	// A file whose path is another's directory could not both be written.
	paths := map[string]bool{}
	for _, f := range files {
		paths[f.Path] = true
	}
	for _, f := range files {
		for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
			if paths[dir] {
				return nil, nil, nil, failed("%s: %s is both a file and a directory", f.Object, dir)
			}
		}
	}
	slices.Sort(kept)
	return files, kept, notes, nil
}

// factoryNextSteps says how the written files take effect, as
// skills.Resolver.Resolve and SyncRepo behave.
func factoryNextSteps(doc *config.Export, scope string, files []factoryFile) string {
	var src config.SkillsSourceSetting
	for _, o := range doc.Objects {
		if o.Scope == store.ScopeOrg && o.Object == config.ObjSkillsSource {
			_ = decodeContent(o, &src)
		}
	}
	var skillNames []string
	for _, f := range files {
		if rest, ok := strings.CutPrefix(f.Path, "skills/"); ok {
			name, _, _ := strings.Cut(rest, "/")
			if !slices.Contains(skillNames, name) {
				skillNames = append(skillNames, name)
			}
		}
	}

	var b strings.Builder
	b.WriteString("Next steps:\n")
	if repo, ok := strings.CutPrefix(scope, "repo:"); ok {
		fmt.Fprintf(&b, "  1. Commit these files as .factory/ in %s and merge them to its default branch.\n", repo)
		b.WriteString("     kōjō reads .factory/ there on a push webhook and when a session starts.\n")
		b.WriteString("  2. factory.yaml and schedules.yaml then become the repository's settings/merge_policy\n")
		b.WriteString("     and schedules: nothing to delete for them. Each later read puts the files back\n")
		b.WriteString("     over an edit made in the dashboard, so change them in git.\n")
		repoSrc := src.Repo
		if repoSrc == "" {
			repoSrc = "git"
		}
		fmt.Fprintf(&b, "  3. Repository skills are read from git only while settings/skills_source has repo: git\n")
		fmt.Fprintf(&b, "     (now: %s). It is org-wide; an admin changes it in the dashboard or with kojo config apply.\n", repoSrc)
	} else {
		b.WriteString("  1. Commit these files as .factory/ in the org's skills repository and merge them to\n")
		b.WriteString("     its default branch.\n")
		org, repo := src.Org, src.SkillsRepo
		if org == "" {
			org = "dashboard"
		}
		if repo == "" {
			repo = "(none)"
		}
		b.WriteString("  2. Org skills are read from git only while settings/skills_source has org: git and\n")
		fmt.Fprintf(&b, "     skills_repo naming that repository (now: org: %s, skills_repo: %s). An admin\n", org, repo)
		b.WriteString("     changes it in the dashboard or with kojo config apply.\n")
	}
	if len(skillNames) > 0 {
		n := 4
		if scope == store.ScopeOrg {
			n = 3
		}
		fmt.Fprintf(&b, "  %d. A dashboard copy shadows the git skill of the same name in its scope until it is\n", n)
		b.WriteString("     deleted; deleting it hands the name to git. Once git has them, delete the copies\n")
		b.WriteString("     (in the dashboard, or with this document):\n\n")
		b.WriteString("    kojo config apply -i - <<'EOF'\n")
		var del config.Export
		del.Version = 1
		for _, name := range skillNames {
			del.Objects = append(del.Objects, config.ExportObject{Scope: scope, Object: config.ObjSkillPrefix + name, Content: map[string]any{"deleted": true}})
		}
		data, _ := marshalYAML(del)
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			b.WriteString("    " + line + "\n")
		}
		b.WriteString("    EOF\n")
	}
	return b.String()
}

// marshalYAML writes v as YAML indented by two spaces, as the .factory/
// examples in the docs are.
func marshalYAML(v any) ([]byte, error) {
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

// decodeContent reads an export object's content into v, through JSON: the
// form the config types are stored and validated in.
func decodeContent(o config.ExportObject, v any) error {
	b, err := json.Marshal(o.Content)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		return failed("%s/%s: %v", o.Scope, o.Object, err)
	}
	return nil
}

// orgTriggerPermission is the org's trigger_permission in the export, or
// the default.
func orgTriggerPermission(doc *config.Export) string {
	mp := config.MergePolicy{}
	for _, o := range doc.Objects {
		if o.Scope == store.ScopeOrg && o.Object == config.ObjMergePolicy {
			_ = decodeContent(o, &mp)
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
