package skills

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// FactoryDir is where a repository keeps its factory-as-code.
const FactoryDir = ".factory"

// MaxKnowledge caps the seed knowledge and AGENTS.md handed to a subagent,
// and the text of a repository's .factory/memory directory a curator
// proposal may leave behind.
const MaxKnowledge = 24 << 10

const (
	// MemoryDir is where a repository keeps its curated knowledge.
	MemoryDir = FactoryDir + "/memory"
	// SourceNotesDir is the directory under MemoryDir that holds the notes
	// on sources, one sources/<server>.md per MCP server.
	SourceNotesDir = "sources"
	// MaxMemoryFile bounds the content a curator proposal writes to one
	// file of MemoryDir.
	MaxMemoryFile = 8 << 10
	// MaxMemoryFiles bounds the files one curator proposal writes.
	MaxMemoryFiles = 10
)

// RepoReader is the part of a forge the resolver needs.
type RepoReader interface {
	GetRepo(ctx context.Context, repo forge.Repo) (*forge.RepoInfo, error)
	ListFiles(ctx context.Context, repo forge.Repo, ref, dir string) ([]string, error)
	GetFile(ctx context.Context, repo forge.Repo, ref, path string) ([]byte, error)
}

// FactoryFile is .factory/factory.yaml: a repository's own settings.
type FactoryFile struct {
	// MergePolicy overrides the org's merge policy for this repository:
	// its mode, merge method and risk rules. Two things a repository cannot
	// decide for itself are ignored here: who may trigger work
	// (trigger_permission is the org's), and auto_merge without an admin's
	// allow_auto_merge on the repository.
	MergePolicy *config.MergePolicy `yaml:"merge_policy,omitempty" json:"merge_policy,omitempty"`
}

// RepoLayer is what a repository's .factory/ directory holds at one commit.
type RepoLayer struct {
	SHA       string
	Skills    map[string]*Skill
	Problems  map[string]string
	AgentsMD  string
	Knowledge string
	// MemoryFiles are the files under .factory/memory that Knowledge was
	// built from, by their path under it, each bounded as Knowledge is, so
	// KnowledgeText(MemoryFiles, "") is Knowledge. A file past Knowledge's
	// cutoff is not read and not here.
	MemoryFiles map[string]string
	Factory     *FactoryFile
	Schedules   *config.Schedules
	// Unreadable holds factory.yaml and schedules.yaml when the forge
	// listed them but reading them failed, with the error. Such a file is
	// neither present nor removed: SyncRepo changes nothing for it, and the
	// layer is not cached, so the next read tries again.
	Unreadable map[string]string
}

// Resolver layers skills: repository, then org, then built-in.
type Resolver struct {
	builtin map[string]*Skill
	cfg     *config.Manager
	forges  func(name string) (RepoReader, bool)

	mu    sync.Mutex
	cache map[string]*RepoLayer // repo ID + "@" + SHA
	order []string
}

// NewResolver loads the built-in skills from builtinFS (one directory per
// skill) and returns a resolver. A broken built-in skill is a build defect,
// so it is an error here.
func NewResolver(builtinFS fs.FS, cfg *config.Manager, forges func(name string) (RepoReader, bool)) (*Resolver, error) {
	builtin, problems := LoadDir(builtinFS, ".")
	if len(problems) > 0 {
		var msgs []string
		for name, p := range problems {
			msgs = append(msgs, name+": "+p)
		}
		sort.Strings(msgs)
		return nil, fmt.Errorf("skills: built-in skills do not load: %s", strings.Join(msgs, "; "))
	}
	for _, s := range builtin {
		s.Layer = LayerBuiltin
	}
	return &Resolver{builtin: builtin, cfg: cfg, forges: forges, cache: map[string]*RepoLayer{}}, nil
}

// Builtin returns the built-in skills. They are read-only: customising one
// forks it into the org scope.
func (r *Resolver) Builtin() map[string]*Skill { return r.builtin }

// BuiltinConfidential reports whether the built-in skill of that name is
// marked confidential. A session that ran one never gets a shareable
// report, even if a repository's copy of the skill dropped the mark.
func (r *Resolver) BuiltinConfidential(name string) bool {
	sk, ok := r.builtin[name]
	return ok && sk.Confidential
}

// LoadDir parses every skill directory under dir of fsys. Directories that
// fail to parse are reported in problems, by name.
func LoadDir(fsys fs.FS, dir string) (skills map[string]*Skill, problems map[string]string) {
	skills, problems = map[string]*Skill{}, map[string]string{}
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return skills, problems
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		files := map[string]string{}
		sub := path.Join(dir, e.Name())
		_ = fs.WalkDir(fsys, sub, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if b, err := fs.ReadFile(fsys, p); err == nil {
				files[strings.TrimPrefix(p, sub+"/")] = string(b)
			}
			return nil
		})
		if _, ok := files[FileSkill]; !ok {
			continue // not a skill directory
		}
		s, err := Parse(files)
		switch {
		case err != nil:
			problems[e.Name()] = err.Error()
		case s.Name != e.Name():
			problems[e.Name()] = fmt.Sprintf("SKILL.md names the skill %q but its directory is %q", s.Name, e.Name())
		default:
			skills[s.Name] = s
		}
	}
	return skills, problems
}

// ParseRepoID splits forge/owner/name.
func ParseRepoID(id string) (forge.Repo, error) {
	name, p, ok := strings.Cut(id, "/")
	if !ok || !strings.Contains(p, "/") {
		return forge.Repo{}, fmt.Errorf("repository %q is not forge/owner/name", id)
	}
	return forge.Repo{Forge: name, Path: p}, nil
}

// ReadRepo reads a repository's .factory/ directory at its default branch.
// Results are cached by commit, so a session start costs one API call when
// nothing changed.
func (r *Resolver) ReadRepo(ctx context.Context, repoID string) (*RepoLayer, error) {
	repo, err := ParseRepoID(repoID)
	if err != nil {
		return nil, err
	}
	reader, ok := r.forges(repo.Forge)
	if !ok {
		return nil, fmt.Errorf("skills: forge %s is not configured", repo.Forge)
	}
	info, err := reader.GetRepo(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("skills: %s: %w", repoID, err)
	}
	cacheKey := repoID + "@" + info.HeadSHA
	r.mu.Lock()
	if l, ok := r.cache[cacheKey]; ok && info.HeadSHA != "" {
		r.mu.Unlock()
		return l, nil
	}
	r.mu.Unlock()

	layer := &RepoLayer{SHA: info.HeadSHA, Skills: map[string]*Skill{}, Problems: map[string]string{}, Unreadable: map[string]string{}}
	ref := info.HeadSHA
	if ref == "" {
		ref = info.DefaultBranch
	}
	read := func(p string) (string, bool) {
		b, err := reader.GetFile(ctx, repo, ref, p)
		if err != nil {
			return "", false
		}
		return string(b), true
	}
	if md, ok := read("AGENTS.md"); ok {
		layer.AgentsMD = truncate(md, MaxKnowledge)
	}
	paths, err := reader.ListFiles(ctx, repo, ref, FactoryDir)
	if err != nil && !errors.Is(err, forge.ErrNotFound) {
		return nil, fmt.Errorf("skills: %s: list %s: %w", repoID, FactoryDir, err)
	}
	sort.Strings(paths)
	bySkill := map[string]map[string]string{}
	layer.MemoryFiles = map[string]string{}
	knowledge := 0 // the length of the knowledge's text so far
	for _, p := range paths {
		rel := strings.TrimPrefix(p, FactoryDir+"/")
		switch {
		case strings.HasPrefix(rel, "skills/"):
			name, file, ok := strings.Cut(strings.TrimPrefix(rel, "skills/"), "/")
			if !ok {
				continue
			}
			if content, ok := read(p); ok {
				if bySkill[name] == nil {
					bySkill[name] = map[string]string{}
				}
				bySkill[name][file] = content
			}
		case strings.HasPrefix(rel, "memory/") && knowledge < MaxKnowledge:
			if content, ok := read(p); ok {
				name := strings.TrimPrefix(rel, "memory/")
				knowledge += len(knowledgeEntry(name, content))
				layer.MemoryFiles[name] = boundMemory(content)
			}
		case rel == "factory.yaml":
			content, err := reader.GetFile(ctx, repo, ref, p)
			if err != nil {
				layer.Unreadable[rel] = err.Error()
				break
			}
			f, err := ParseFactory(content)
			if err != nil {
				layer.Problems[rel] = err.Error()
				break
			}
			layer.Factory = f
		case rel == "schedules.yaml":
			content, err := reader.GetFile(ctx, repo, ref, p)
			if err != nil {
				layer.Unreadable[rel] = err.Error()
				break
			}
			s, err := ParseSchedules(content)
			if err != nil {
				layer.Problems[rel] = err.Error()
			} else {
				layer.Schedules = s
			}
		}
	}
	layer.Knowledge = KnowledgeText(layer.MemoryFiles, "")
	for name, files := range bySkill {
		if _, ok := files[FileSkill]; !ok {
			continue
		}
		s, err := Parse(files)
		switch {
		case err != nil:
			layer.Problems[name] = err.Error()
		case s.Name != name:
			layer.Problems[name] = fmt.Sprintf("SKILL.md names the skill %q but its directory is %q", s.Name, name)
		default:
			s.Layer, s.SHA = LayerRepo, info.HeadSHA
			layer.Skills[name] = s
		}
	}

	if len(layer.Unreadable) > 0 {
		// A file the forge failed to give is read again next time.
		return layer, nil
	}
	r.mu.Lock()
	r.cache[cacheKey] = layer
	r.order = append(r.order, cacheKey)
	if len(r.order) > 256 {
		delete(r.cache, r.order[0])
		r.order = r.order[1:]
	}
	r.mu.Unlock()
	return layer, nil
}

// ParseSchedules reads a schedules.yaml: either a list of schedules or a
// document with a schedules: key.
func ParseSchedules(b []byte) (*config.Schedules, error) {
	var s config.Schedules
	if err := strictYAML(b, &s); err != nil {
		var list []config.Schedule
		if yaml.Unmarshal(b, &list) != nil {
			return nil, err
		}
		s.Schedules = list
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// KnowledgeText is the repository knowledge a subagent is shown, made from
// the files under .factory/memory by their path under it: each file under
// a "## <path>" header, trimmed, in path order, files under skipDir left
// out, cut at MaxKnowledge as the resolver cuts it.
func KnowledgeText(files map[string]string, skipDir string) string {
	paths := make([]string, 0, len(files))
	for p := range files {
		if skipDir != "" && strings.HasPrefix(p, skipDir+"/") {
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var b strings.Builder
	for _, p := range paths {
		if b.Len() >= MaxKnowledge {
			break
		}
		b.WriteString(knowledgeEntry(p, files[p]))
	}
	return truncate(b.String(), MaxKnowledge)
}

func knowledgeEntry(path, content string) string {
	return fmt.Sprintf("## %s\n\n%s\n\n", path, strings.TrimSpace(content))
}

// boundMemory keeps a file of .factory/memory as it was read when it fits
// the knowledge, and otherwise what of it the knowledge can show, so the
// layer kept per commit stays bounded and KnowledgeText of the kept files
// is the knowledge itself.
func boundMemory(content string) string {
	if len(content) <= MaxKnowledge {
		return content
	}
	if t := strings.TrimSpace(content); len(t) <= MaxKnowledge {
		return t
	}
	return truncate(strings.TrimSpace(content), MaxKnowledge)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n[truncated]"
}

// Resolve returns the skills a repository's sessions use. Resolution order
// is the repository's own skills, the org's, then the built-in ones; each
// skill records the layers it shadows. Skills whose kit asks for more than
// the scope's egress limits allow are dropped and reported. An empty repoID
// resolves org and built-in skills only.
func (r *Resolver) Resolve(ctx context.Context, repoID string, snap *config.Snapshot) (*Set, error) {
	set := &Set{Skills: map[string]*Skill{}, Problems: map[string]string{}}
	layers := []map[string]*Skill{}

	// Repository layer.
	if repoID != "" {
		repoSkills := map[string]*Skill{}
		layer, err := r.ReadRepo(ctx, repoID)
		if err != nil {
			return nil, err
		}
		set.RepoSHA, set.AgentsMD, set.Knowledge = layer.SHA, layer.AgentsMD, layer.Knowledge
		set.MemoryFiles = layer.MemoryFiles
		if snap.SkillsSource.Repo != "dashboard" {
			for n, s := range layer.Skills {
				repoSkills[n] = s
			}
			for n, p := range layer.Problems {
				set.Problems[LayerRepo+"/"+n] = p
			}
		}
		// Dashboard-managed skills of the repository's scope.
		r.addDashboard(store.RepoScope(repoID), LayerRepo, repoSkills, set)
		layers = append(layers, repoSkills)
	}

	// Org layer.
	orgSkills := map[string]*Skill{}
	if snap.SkillsSource.Org == "git" && snap.SkillsSource.SkillsRepo != "" && snap.SkillsSource.SkillsRepo != repoID {
		layer, err := r.ReadRepo(ctx, snap.SkillsSource.SkillsRepo)
		if err != nil {
			set.Problems[LayerOrg+"/*"] = err.Error()
		} else {
			for n, s := range layer.Skills {
				c := *s
				c.Layer = LayerOrg
				orgSkills[n] = &c
			}
			for n, p := range layer.Problems {
				set.Problems[LayerOrg+"/"+n] = p
			}
		}
	}
	r.addDashboard(store.ScopeOrg, LayerOrg, orgSkills, set)
	layers = append(layers, orgSkills, r.builtin)

	for i, layer := range layers {
		for name, s := range layer {
			if _, taken := set.Skills[name]; taken {
				continue
			}
			if repoID != "" && !snap.SkillAllowed(repoID, name) {
				continue
			}
			// Built-in kits are part of the release; everything else must
			// stay inside the admin-approved limits.
			if s.Layer != LayerBuiltin {
				if err := s.CheckLimits(snap.Egress); err != nil {
					set.Problems[s.Layer+"/"+name] = err.Error()
					continue
				}
			}
			c := *s
			c.Overrides = nil
			for _, lower := range layers[i+1:] {
				if l, ok := lower[name]; ok {
					c.Overrides = append(c.Overrides, l.Layer)
				}
			}
			set.Skills[name] = &c
		}
	}
	return set, nil
}

// addDashboard puts the dashboard-managed skills of scope into a layer that
// holds the scope's git skills: a dashboard copy shadows the git skill of its
// name. A deleted copy shadows nothing, so the git skill of that name, if
// any, applies again; git-backed skills cannot be deleted from the dashboard.
func (r *Resolver) addDashboard(scope, layer string, into map[string]*Skill, set *Set) {
	if r.cfg == nil {
		return
	}
	for name, ds := range r.cfg.Skills(scope) {
		if ds.Deleted {
			continue
		}
		s, err := Parse(ds.Files)
		if err != nil {
			set.Problems[layer+"/"+name] = err.Error()
			continue
		}
		s.Layer, s.Revision = layer, ds.Revision
		into[name] = s
	}
}

// Index describes a resolved set for the skill index table.
func Index(repoID string, set *Set) []store.SkillIndexEntry {
	out := make([]store.SkillIndexEntry, 0, len(set.Skills))
	for _, name := range set.Names() {
		s := set.Skills[name]
		out = append(out, store.SkillIndexEntry{Repo: repoID, Name: name, Layer: s.Layer, Revision: s.Revision,
			SHA: s.SHA, Description: s.Description, Overrides: s.Overrides})
	}
	return out
}

// SyncRepo copies a repository's git-managed settings (factory.yaml and
// schedules.yaml) into its config scope, so they take effect like any other
// day-2 change, and rebuilds its skill index. It is called on push webhooks
// and before a session starts.
func (r *Resolver) SyncRepo(ctx context.Context, st store.Store, repoID string, snap *config.Snapshot) (*Set, error) {
	layer, err := r.ReadRepo(ctx, repoID)
	if err != nil {
		return nil, err
	}
	author := "git:" + shortSHA(layer.SHA)
	put := func(object string, v any) error {
		_, err := r.cfg.Put(ctx, store.RepoScope(repoID), object, v, author, "from "+FactoryDir+" at "+shortSHA(layer.SHA))
		if err != nil && !errors.Is(err, config.ErrUnchanged) {
			return err
		}
		return nil
	}
	if r.cfg != nil {
		// A file that does not parse, or that the forge listed but failed to
		// give, changes nothing.
		_, schedulesBroken := layer.Problems["schedules.yaml"]
		_, factoryBroken := layer.Problems["factory.yaml"]
		if _, ok := layer.Unreadable["schedules.yaml"]; ok {
			schedulesBroken = true
		}
		if _, ok := layer.Unreadable["factory.yaml"]; ok {
			factoryBroken = true
		}
		switch {
		case layer.Schedules != nil:
			if err := put(config.ObjSchedules, layer.Schedules); err != nil {
				return nil, err
			}
		case schedulesBroken:
			// A file that does not parse changes nothing: the schedules of
			// the last good version keep running.
		default:
			// The file was removed: its schedules stop. A list that was
			// written through the API or `kojo config apply` did not come
			// from the file and is left alone.
			if rev, had := r.cfg.Active(store.RepoScope(repoID), config.ObjSchedules); had && strings.HasPrefix(rev.Author, "git:") {
				if err := put(config.ObjSchedules, config.Schedules{Schedules: []config.Schedule{}}); err != nil {
					return nil, err
				}
			}
		}
		switch {
		case layer.Factory != nil && layer.Factory.MergePolicy != nil:
			// Who may trigger work is not the repository's to decide.
			mp := SyncedMergePolicy(*layer.Factory.MergePolicy, r.cfg.Snapshot("").MergePolicy.TriggerPermission)
			if err := put(config.ObjMergePolicy, mp); err != nil {
				return nil, err
			}
		case factoryBroken:
		default:
			// No factory.yaml, or one without a merge policy: an override
			// that came from git is taken back. One set in the dashboard is
			// left alone.
			if rev, had := r.cfg.Active(store.RepoScope(repoID), config.ObjMergePolicy); had && strings.HasPrefix(rev.Author, "git:") {
				if err := put(config.ObjMergePolicy, config.MergePolicy{Inherit: true}); err != nil {
					return nil, err
				}
			}
		}
	}
	set, err := r.Resolve(ctx, repoID, snap)
	if err != nil {
		return nil, err
	}
	if st != nil {
		if err := st.ReplaceSkillIndex(ctx, repoID, Index(repoID, set)); err != nil {
			return nil, err
		}
	}
	return set, nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
