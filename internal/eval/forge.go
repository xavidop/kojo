package eval

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// fixtureForgeName is the name of the in-memory forge a case seeds. Its
// repository is <skill>/<case>.
const fixtureForgeName = "fixture"

// ForgeSeed is what a case puts on the forge its session reads: issues and
// pull requests, with their comments. The session gets an in-memory forge
// (forgetest) holding them, so get_issue, list_issues, list_pull_requests,
// get_pr, get_pr_diff and comment behave as on a repository. Times are ages counted back from
// the moment the forge is built, which is when the session first uses it.
type ForgeSeed struct {
	Issues       []SeedIssue `yaml:"issues,omitempty"`
	PullRequests []SeedPR    `yaml:"pull_requests,omitempty"`
}

// SeedIssue is one issue of a ForgeSeed. It was last updated by its last
// comment, or when it was opened if it has none.
type SeedIssue struct {
	Number int    `yaml:"number"`
	Title  string `yaml:"title"`
	Body   string `yaml:"body,omitempty"`
	// Author defaults to alice.
	Author string   `yaml:"author,omitempty"`
	Labels []string `yaml:"labels,omitempty"`
	// State is open (the default) or closed.
	State string `yaml:"state,omitempty"`
	// Opened is how long ago the issue was opened. Default: just now.
	Opened Age `yaml:"opened,omitempty"`
	// Comments are oldest first.
	Comments []SeedComment `yaml:"comments,omitempty"`
}

// SeedPR is one pull request of a ForgeSeed. It was last updated by its last
// comment, or when it was closed or merged, or opened, whichever is latest.
type SeedPR struct {
	Number int    `yaml:"number"`
	Title  string `yaml:"title"`
	Body   string `yaml:"body,omitempty"`
	// Author defaults to alice.
	Author string `yaml:"author,omitempty"`
	// Head is the pull request's branch, patch-<number> by default; Base
	// is the branch it targets, main by default.
	Head string `yaml:"head,omitempty"`
	Base string `yaml:"base,omitempty"`
	// State is open (the default), closed or merged.
	State string `yaml:"state,omitempty"`
	Draft bool   `yaml:"draft,omitempty"`
	// Opened is how long ago the pull request was opened. Default: just
	// now.
	Opened Age `yaml:"opened,omitempty"`
	// Closed is how long ago a closed or merged pull request was closed or
	// merged: no earlier than it was opened. Default: just now.
	Closed Age `yaml:"closed,omitempty"`
	// Diff names a file of the case directory with the pull request's
	// unified diff, which get_pr_diff returns.
	Diff string `yaml:"diff,omitempty"`
	// Comments are oldest first.
	Comments []SeedComment `yaml:"comments,omitempty"`
}

// SeedComment is a comment on a seeded issue or pull request.
type SeedComment struct {
	// Author defaults to alice.
	Author string `yaml:"author,omitempty"`
	Body   string `yaml:"body"`
	// Age is how long ago it was posted: no earlier than the issue was
	// opened, and no earlier than the comment before it.
	Age Age `yaml:"age,omitempty"`
}

// Age is how long before the forge was built something happened: a Go
// duration (90m, 36h) or a whole number of days (14d).
type Age time.Duration

// UnmarshalYAML reads an Age from a scalar.
func (a *Age) UnmarshalYAML(n *yaml.Node) error {
	d, err := parseAge(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*a = Age(d)
	return nil
}

func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("age %q is not a number of days", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("age %q is neither a duration such as 36h nor a number of days such as 14d", s)
	}
	return d, nil
}

// item returns the title and body of the seeded issue or pull request
// number, and whether it is a pull request.
func (s *ForgeSeed) item(number int) (title, body string, isPR, ok bool) {
	if s == nil {
		return "", "", false, false
	}
	for _, is := range s.Issues {
		if is.Number == number {
			return is.Title, is.Body, false, true
		}
	}
	for _, pr := range s.PullRequests {
		if pr.Number == number {
			return pr.Title, pr.Body, true, true
		}
	}
	return "", "", false, false
}

// validate checks a seed without building it: numbers, states, the order
// of comments, and that every diff file exists in the case directory dir.
func (s *ForgeSeed) validate(fsys fs.FS, dir string) error {
	seen := map[int]bool{}
	number := func(n int, title string) error {
		switch {
		case n <= 0:
			return fmt.Errorf("%q needs a number above 0", title)
		case seen[n]:
			return fmt.Errorf("number %d is used twice: issues and pull requests share numbers", n)
		case strings.TrimSpace(title) == "":
			return fmt.Errorf("#%d has no title", n)
		}
		seen[n] = true
		return nil
	}
	for _, is := range s.Issues {
		if err := number(is.Number, is.Title); err != nil {
			return err
		}
		if is.State != "" && is.State != "open" && is.State != "closed" {
			return fmt.Errorf("issue #%d: state %q is not open or closed", is.Number, is.State)
		}
		if err := checkComments(is.Number, is.Opened, is.Comments); err != nil {
			return err
		}
	}
	for _, pr := range s.PullRequests {
		if err := number(pr.Number, pr.Title); err != nil {
			return err
		}
		if pr.State != "" && pr.State != "open" && pr.State != "closed" && pr.State != "merged" {
			return fmt.Errorf("pull request #%d: state %q is not open, closed or merged", pr.Number, pr.State)
		}
		if pr.Head != "" && pr.Head == pr.Base {
			return fmt.Errorf("pull request #%d: head and base are both %q", pr.Number, pr.Head)
		}
		switch {
		case pr.Closed != 0 && pr.State != "closed" && pr.State != "merged":
			return fmt.Errorf("pull request #%d: closed is for a closed or merged pull request", pr.Number)
		case pr.Closed > pr.Opened:
			return fmt.Errorf("pull request #%d: closed before it was opened", pr.Number)
		}
		if pr.Diff != "" {
			if !fs.ValidPath(pr.Diff) {
				return fmt.Errorf("pull request #%d: diff %q is not a path in the case directory", pr.Number, pr.Diff)
			}
			if _, err := fs.Stat(fsys, path.Join(dir, pr.Diff)); err != nil {
				return fmt.Errorf("pull request #%d: diff %s: %w", pr.Number, pr.Diff, err)
			}
		}
		if err := checkComments(pr.Number, pr.Opened, pr.Comments); err != nil {
			return err
		}
	}
	return nil
}

func checkComments(number int, opened Age, comments []SeedComment) error {
	prev := opened
	for i, c := range comments {
		if strings.TrimSpace(c.Body) == "" {
			return fmt.Errorf("#%d: comment %d has no body", number, i+1)
		}
		if c.Age > prev {
			return fmt.Errorf("#%d: comment %d is older than what comes before it: comments are oldest first, after the opening", number, i+1)
		}
		prev = c.Age
	}
	return nil
}

// build makes the in-memory forge of a case: the repository <name> (the
// fixture name, <skill>/<case>) on a forge called "fixture", holding the
// seeded issues and pull requests with times counted back from now. dir is
// the case directory the diff files are read from.
func (s *ForgeSeed) build(fsys fs.FS, dir, name string, now time.Time) (*forgetest.Fake, forge.Repo, error) {
	if err := s.validate(fsys, dir); err != nil {
		return nil, forge.Repo{}, err
	}
	f := forgetest.New(fixtureForgeName)
	at := func(a Age) { t := now.Add(-time.Duration(a)); f.SetClock(func() time.Time { return t }) }
	repo := f.AddRepo(name, "", nil)
	for _, is := range s.Issues {
		opened := now.Add(-time.Duration(is.Opened))
		f.AddIssue(repo, forge.Issue{Number: is.Number, Title: is.Title, Body: is.Body, Author: is.Author,
			Labels: is.Labels, State: is.State, CreatedAt: opened, UpdatedAt: opened})
		for _, c := range is.Comments {
			at(c.Age)
			f.AddComment(repo, is.Number, author(c.Author), c.Body)
		}
	}
	for _, pr := range s.PullRequests {
		head := pr.Head
		if head == "" {
			head = fmt.Sprintf("patch-%d", pr.Number)
		}
		base := pr.Base
		if base == "" {
			base = forgetest.DefaultBranch
		}
		for _, b := range []string{base, head} {
			if _, ok := f.Branch(repo, b); !ok {
				f.SeedCommit(repo, b, "seed "+b, nil)
			}
		}
		opened := now.Add(-time.Duration(pr.Opened))
		seed := forge.PullRequest{Number: pr.Number, Title: pr.Title, Body: pr.Body, Author: pr.Author,
			Head: head, Base: base, State: pr.State, Draft: pr.Draft, CreatedAt: opened, UpdatedAt: opened}
		if pr.State == "closed" || pr.State == "merged" {
			seed.UpdatedAt = now.Add(-time.Duration(pr.Closed))
			if pr.State == "merged" {
				seed.MergedAt = seed.UpdatedAt
			}
		}
		f.AddPR(repo, seed)
		if pr.Diff != "" {
			b, err := fs.ReadFile(fsys, path.Join(dir, pr.Diff))
			if err != nil {
				return nil, forge.Repo{}, err
			}
			f.SetPRDiff(repo, pr.Number, string(b))
		}
		for _, c := range pr.Comments {
			at(c.Age)
			f.AddComment(repo, pr.Number, author(c.Author), c.Body)
		}
	}
	f.SetClock(time.Now)
	return f, repo, nil
}

func author(a string) string {
	if a == "" {
		return "alice"
	}
	return a
}

// FixtureForge returns the function the engine opens a fixture's forge
// with. The name "<skill>/<case>" builds a new in-memory forge holding what
// the case's forge section seeds, its times counted back from now. A case
// without a forge section is forge.ErrNotFound.
func FixtureForge(fsys fs.FS) func(name string) (forge.Forge, forge.Repo, error) {
	return func(name string) (forge.Forge, forge.Repo, error) {
		skill, cs, ok := strings.Cut(name, "/")
		if !ok || strings.Contains(name, "..") || strings.Contains(cs, "/") {
			return nil, forge.Repo{}, fmt.Errorf("eval: %q is not a fixture name", name)
		}
		c, err := readCase(fsys, skill, cs)
		if err != nil {
			return nil, forge.Repo{}, err
		}
		if c.Forge == nil {
			return nil, forge.Repo{}, fmt.Errorf("eval: fixture %s seeds no forge: %w", name, forge.ErrNotFound)
		}
		f, repo, err := c.Forge.build(fsys, path.Join("fixtures", name), name, time.Now())
		if err != nil {
			return nil, forge.Repo{}, fmt.Errorf("eval: fixture %s: forge: %w", name, err)
		}
		return f, repo, nil
	}
}

// errNoTask is returned for a case that has neither a task nor a seeded
// issue or pull request to take one from.
var errNoTask = errors.New("has no task")
