package eval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// fixturesDir is the directory of a fixtures file system (evals.FS) that
// holds one directory per skill.
const fixturesDir = "fixtures"

// Factory is a repository's own skills and their eval fixtures, read from
// its .factory directory on disk: what `kojo eval --local --factory` runs.
// skills/<name>/ are the skills, in the layout the server reads them in;
// evals/<skill>/<case>/ are their cases, in the layout of evals/fixtures.
type Factory struct {
	// Skills are the skills of skills/ that parse, by name.
	Skills map[string]*skills.Skill
	// Problems are the skills of skills/ that do not, by name.
	Problems map[string]string
	// Fixtures holds fixtures/<skill>/<case>/ like evals.FS: the cases of
	// evals/<skill>/ for each skill that has that directory, the built-in
	// cases for every other skill.
	Fixtures fs.FS
	// Evaluated are the skills evals/ has a directory for, sorted.
	Evaluated []string

	root *os.Root
}

// LoadFactory reads dir, a repository's .factory directory, over the
// built-in fixtures. Nothing is read through a symbolic link that leads out
// of dir. Close releases the directory.
func LoadFactory(dir string, builtin fs.FS) (*Factory, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("eval: %w", err)
	}
	fsys := root.FS()
	f := &Factory{root: root}
	f.Skills, f.Problems = skills.LoadDir(fsys, "skills")
	var own fs.FS
	if info, err := fs.Stat(fsys, "evals"); err == nil && info.IsDir() {
		if own, err = fs.Sub(fsys, "evals"); err != nil {
			_ = root.Close()
			return nil, fmt.Errorf("eval: %w", err)
		}
	}
	if len(f.Skills) == 0 && len(f.Problems) == 0 && own == nil {
		_ = root.Close()
		return nil, fmt.Errorf("eval: %s holds neither skills/ nor evals/", dir)
	}
	if f.Fixtures, err = Layered(own, builtin); err != nil {
		_ = root.Close()
		return nil, err
	}
	if l, ok := f.Fixtures.(*layered); ok {
		for name := range l.skills {
			f.Evaluated = append(f.Evaluated, name)
		}
		sort.Strings(f.Evaluated)
	}
	return f, nil
}

// Close releases the directory LoadFactory opened.
func (f *Factory) Close() error { return f.root.Close() }

// Install makes the factory's skills skills of the org scope of cfg. An eval
// session has no repository, so it resolves org and built-in skills only:
// installed there, a repository's skill comes before the built-in skill of
// the same name, as it does in that repository's sessions, and is held to
// the same egress limits.
func (f *Factory) Install(ctx context.Context, cfg *config.Manager, author string) error {
	names := make([]string, 0, len(f.Skills))
	for name := range f.Skills {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjSkillPrefix+name, config.SkillFiles{Files: f.Skills[name].Files},
			author, "a repository's skill, for a local eval")
		if err != nil && !errors.Is(err, config.ErrUnchanged) {
			return fmt.Errorf("eval: skill %s: %w", name, err)
		}
	}
	return nil
}

// Dropped says why a skill of the factory is not what an eval session runs
// under its name: the problem set, resolved after Install, records for it,
// such as a kit that asks for more egress than the scope allows. Empty when
// it runs, or when the factory has no skill of that name.
func (f *Factory) Dropped(set *skills.Set, name string) string {
	if _, ok := f.Skills[name]; !ok {
		return ""
	}
	return set.Problems[skills.LayerOrg+"/"+name]
}

// Layered returns the fixtures of base (fixtures/<skill>/<case>/, as in
// evals.FS) with those of own laid over them. own holds <skill>/<case>/: a
// skill with a directory there takes its cases from it alone, and every
// other skill keeps those of base. With own nil it returns base.
func Layered(own, base fs.FS) (fs.FS, error) {
	if own == nil {
		return base, nil
	}
	entries, err := fs.ReadDir(own, ".")
	if err != nil {
		return nil, fmt.Errorf("eval: %w", err)
	}
	l := &layered{own: own, base: base, skills: map[string]fs.DirEntry{}}
	for _, e := range entries {
		if e.IsDir() {
			l.skills[e.Name()] = e
		}
	}
	return l, nil
}

// layered is the file system Layered returns. Only "." and fixtures are
// directories of its own; every other path is one of own or one of base.
type layered struct {
	own, base fs.FS
	// skills are the skill directories of own.
	skills map[string]fs.DirEntry
}

// route says which file system holds name, and under which name.
func (l *layered) route(name string) (fs.FS, string) {
	rest, ok := strings.CutPrefix(name, fixturesDir+"/")
	if !ok {
		return l.base, name
	}
	skill, _, _ := strings.Cut(rest, "/")
	if _, own := l.skills[skill]; own {
		return l.own, rest
	}
	return l.base, name
}

func (l *layered) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." || name == fixturesDir {
		entries, err := l.ReadDir(name)
		if err != nil {
			return nil, err
		}
		return &dirFile{info: dirInfo(name), entries: entries}, nil
	}
	fsys, p := l.route(name)
	f, err := fsys.Open(p)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: unwrapPath(err)}
	}
	return f, nil
}

func (l *layered) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	switch name {
	case ".":
		base, err := fs.ReadDir(l.base, ".")
		if err != nil {
			return nil, err
		}
		out := []fs.DirEntry{fs.FileInfoToDirEntry(dirInfo(fixturesDir))}
		for _, e := range base {
			if e.Name() != fixturesDir {
				out = append(out, e)
			}
		}
		sortEntries(out)
		return out, nil
	case fixturesDir:
		base, err := fs.ReadDir(l.base, fixturesDir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		out := make([]fs.DirEntry, 0, len(base)+len(l.skills))
		for _, e := range base {
			if _, own := l.skills[e.Name()]; !own {
				out = append(out, e)
			}
		}
		for _, e := range l.skills {
			out = append(out, e)
		}
		sortEntries(out)
		return out, nil
	}
	fsys, p := l.route(name)
	entries, err := fs.ReadDir(fsys, p)
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: unwrapPath(err)}
	}
	return entries, nil
}

func sortEntries(entries []fs.DirEntry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
}

// unwrapPath takes the cause out of a *fs.PathError, so the error can name
// the path as the layered file system knows it.
func unwrapPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// dirInfo describes a directory of the layered file system itself.
type dirInfo string

func (d dirInfo) Name() string     { return string(d) }
func (dirInfo) Size() int64        { return 0 }
func (dirInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o555 }
func (dirInfo) ModTime() time.Time { return time.Time{} }
func (dirInfo) IsDir() bool        { return true }
func (dirInfo) Sys() any           { return nil }

// dirFile is an open directory of the layered file system itself.
type dirFile struct {
	info    fs.FileInfo
	entries []fs.DirEntry
	off     int
}

func (d *dirFile) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *dirFile) Close() error               { return nil }
func (d *dirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.Name(), Err: errors.New("is a directory")}
}

func (d *dirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	rest := d.entries[d.off:]
	if n <= 0 {
		d.off = len(d.entries)
		return rest, nil
	}
	if len(rest) == 0 {
		return nil, io.EOF
	}
	n = min(n, len(rest))
	d.off += n
	return rest[:n], nil
}
