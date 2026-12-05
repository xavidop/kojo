package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/client"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/factory"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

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

// checkPRScope reads the --scope of --pr: a repository, never the org.
func checkPRScope(scope string) (string, error) {
	if scope == "" {
		return "", usage("--pr needs --scope repo:<forge/owner/name>")
	}
	repo, ok := strings.CutPrefix(scope, "repo:")
	if !ok {
		return "", usage("--pr moves a repository's settings: --scope repo:<forge/owner/name>, not %q", scope)
	}
	if _, err := skills.ParseRepoID(repo); err != nil {
		return "", usage("--scope: %v", err)
	}
	return repo, nil
}

// printMove prints the pull request a move opened, and the files.
func printMove(g *globals, ans *client.FactoryMoveAnswer) {
	g.printf("opened pull request #%d: %s\n", ans.PullRequest.Number, ans.PullRequest.URL)
	for _, p := range ans.Created {
		g.printf("created    %s\n", p)
	}
	for _, p := range ans.LeftAlone {
		g.printf("left alone %s\n", p)
	}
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
	planned, kept, notes, err := factory.Plan(doc, scope)
	if err != nil {
		return failed("%v", err)
	}
	// Each file with what writing it does: written, unchanged or replaced.
	type plannedFile struct {
		factory.File
		state string
	}
	files := make([]plannedFile, len(planned))
	for i, f := range planned {
		files[i] = plannedFile{File: f}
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
	row(w, "\n%s", factoryNextSteps(doc, scope, planned))
	return nil
}

// factoryNextSteps says how the written files take effect, as
// skills.Resolver.Resolve and SyncRepo behave.
func factoryNextSteps(doc *config.Export, scope string, files []factory.File) string {
	var src config.SkillsSourceSetting
	for _, o := range doc.Objects {
		if o.Scope == store.ScopeOrg && o.Object == config.ObjSkillsSource {
			_ = factory.DecodeContent(o, &src)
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
		b.WriteString("     and schedules: nothing to delete for them. From then on,\n")
		b.WriteString("     an edit of them made in kōjō opens a pull request that changes the file.\n")
		b.WriteString("     (kojo config export --scope " + scope + " --pr opens the pull request with\n")
		b.WriteString("     factory.yaml and schedules.yaml itself, without a checkout.)\n")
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
		data, _ := factory.MarshalYAML(del)
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			b.WriteString("    " + line + "\n")
		}
		b.WriteString("    EOF\n")
	}
	return b.String()
}
