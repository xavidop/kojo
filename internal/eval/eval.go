// Package eval runs skills against fixture repositories (design §10). A
// case is a small repository plus a task, and for a skill that reads the
// forge, the issues and pull requests it reads (forge.go); the skill runs on
// it as a dry run in a throwaway sandbox, and the case passes when the goal
// critic accepts the result. A skill must reach the configured pass rate before a draft of
// it can be activated.
package eval

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/store"
)

// Case is one eval fixture.
type Case struct {
	Skill string `yaml:"-"`
	Name  string `yaml:"-"`
	// Task is what the skill is asked to do. A case with a Number may leave
	// it out: the task is then the title and body of that issue or pull
	// request, as a forge event would bring them.
	Task string `yaml:"task"`
	// Inputs are values handed to the skill, as an earlier skill would
	// have recorded them (REPRO_CMD for fix-bug).
	Inputs map[string]string `yaml:"inputs,omitempty"`
	// Reference is the human fix as a unified diff, when the fixture has
	// one (reference.patch). The run's diff is compared with it.
	Reference string `yaml:"-"`
	// References is set when the fixture brings reference repositories: a
	// references/ directory with one directory per repository and,
	// optionally, <name>.diff and <name>.md next to it. The engine places
	// them where it would clone a real one (.kojo/refs/<name>).
	References bool `yaml:"-"`
	// Number is the issue or pull request the request is about, as a forge
	// event names it. Forge must seed it; the request is about a pull
	// request when it is seeded as one.
	Number int `yaml:"number,omitempty"`
	// Forge is what the case puts on the forge its session reads: issues,
	// pull requests and comments (forge.go). Without it the forge tools
	// fail, as in any session without a repository.
	Forge *ForgeSeed `yaml:"forge,omitempty"`
	// MCP gives tools of settings/mcp's servers canned answers, by server
	// and tool: an eval is a dry run and never reaches a real server. A call
	// it gives no answer is "not available in a dry run".
	MCP map[string]map[string]mcpclient.Canned `yaml:"mcp,omitempty"`
}

// IsPR reports whether the case's request is about a pull request.
func (c Case) IsPR() bool {
	_, _, isPR, _ := c.Forge.item(c.Number)
	return isPR
}

// Cases lists the fixtures of a skill in fsys (fixtures/<skill>/<case>).
func Cases(fsys fs.FS, skill string) ([]Case, error) {
	dir := path.Join("fixtures", skill)
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("eval: skill %s has no fixtures", skill)
	}
	var out []Case
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		c, err := readCase(fsys, skill, e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("eval: skill %s has no fixtures", skill)
	}
	return out, nil
}

// readCase reads and checks one case: fixtures/<skill>/<name>.
func readCase(fsys fs.FS, skill, name string) (Case, error) {
	dir := path.Join("fixtures", skill, name)
	b, err := fs.ReadFile(fsys, path.Join(dir, "case.yaml"))
	if err != nil {
		return Case{}, fmt.Errorf("eval: fixture %s/%s has no case.yaml", skill, name)
	}
	c := Case{Skill: skill, Name: name}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return Case{}, fmt.Errorf("eval: fixture %s/%s: %w", skill, name, err)
	}
	if c.Forge != nil {
		if err := c.Forge.validate(fsys, dir); err != nil {
			return Case{}, fmt.Errorf("eval: fixture %s/%s: forge: %w", skill, name, err)
		}
	}
	if err := validateMCP(c.MCP); err != nil {
		return Case{}, fmt.Errorf("eval: fixture %s/%s: mcp: %w", skill, name, err)
	}
	if c.Number != 0 {
		title, body, _, ok := c.Forge.item(c.Number)
		if !ok {
			return Case{}, fmt.Errorf("eval: fixture %s/%s: number %d is not an issue or pull request its forge seeds", skill, name, c.Number)
		}
		// Like a forge event, the request is the issue or pull request
		// itself unless the case says otherwise.
		if strings.TrimSpace(c.Task) == "" {
			c.Task = strings.TrimSpace(title + "\n\n" + body)
		}
	}
	if strings.TrimSpace(c.Task) == "" {
		return Case{}, fmt.Errorf("eval: fixture %s/%s %w", skill, name, errNoTask)
	}
	if ref, err := fs.ReadFile(fsys, path.Join(dir, "reference.patch")); err == nil {
		c.Reference = string(ref)
	}
	if info, err := fs.Stat(fsys, path.Join(dir, referencesDir)); err == nil && info.IsDir() {
		c.References = true
	}
	return c, nil
}

// Skills lists the skills that have fixtures.
func Skills(fsys fs.FS) []string {
	entries, _ := fs.ReadDir(fsys, "fixtures")
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// referencesDir is the directory of a fixture that holds its reference
// repositories.
const referencesDir = "references"

// Fixture returns the function the engine opens a fixture with. The name
// "<skill>/<case>" opens the case's repository, and
// "<skill>/<case>/references" the directory of its reference repositories.
func Fixture(fsys fs.FS) func(name string) (fs.FS, error) {
	return func(name string) (fs.FS, error) {
		dir := "repo"
		if base, ok := strings.CutSuffix(name, "/"+referencesDir); ok {
			name, dir = base, referencesDir
		}
		if strings.Contains(name, "..") || strings.Count(name, "/") != 1 {
			return nil, fmt.Errorf("eval: %q is not a fixture name", name)
		}
		sub, err := fs.Sub(fsys, path.Join("fixtures", name, dir))
		if err != nil {
			return nil, err
		}
		if _, err := fs.Stat(sub, "."); err != nil {
			return nil, fmt.Errorf("eval: fixture %s has no %s directory", name, dir)
		}
		return sub, nil
	}
}

// validateMCP checks a case's canned MCP answers: each server is one
// settings/mcp could list, and each answers at least one named tool.
func validateMCP(m map[string]map[string]mcpclient.Canned) error {
	servers := make([]string, 0, len(m))
	for s := range m {
		servers = append(servers, s)
	}
	sort.Strings(servers)
	var errs []error
	for _, s := range servers {
		switch {
		case !config.MCPNameRE.MatchString(s):
			errs = append(errs, fmt.Errorf("%q is not an MCP server name (lowercase letters, digits and dashes, 1 to 20)", s))
			continue
		case s == config.ReservedMCPName:
			errs = append(errs, fmt.Errorf("%q is reserved: it is kōjō's own server", s))
			continue
		case len(m[s]) == 0:
			errs = append(errs, fmt.Errorf("%s gives no tool an answer", s))
		}
		for tool := range m[s] {
			if tool == "" {
				errs = append(errs, fmt.Errorf("%s: a tool name is empty", s))
			}
		}
	}
	return errors.Join(errs...)
}

// FixtureMCP returns the function the engine reads a fixture's canned MCP
// answers with, by fixture name ("<skill>/<case>"): server, then tool. A
// case that gives none returns an empty map.
func FixtureMCP(fsys fs.FS) func(name string) (map[string]map[string]mcpclient.Canned, error) {
	return func(name string) (map[string]map[string]mcpclient.Canned, error) {
		skill, cs, ok := strings.Cut(name, "/")
		if !ok || strings.Contains(name, "..") || strings.Contains(cs, "/") {
			return nil, fmt.Errorf("eval: %q is not a fixture name", name)
		}
		c, err := readCase(fsys, skill, cs)
		if err != nil {
			return nil, err
		}
		return c.MCP, nil
	}
}

// Runner runs evals through the engine, as ordinary dry-run sessions.
type Runner struct {
	Engine *core.Engine
	Store  store.Store
	// FS holds the fixtures.
	FS  fs.FS
	Log *slog.Logger
	// CaseTimeout bounds one case. Default 30 minutes.
	CaseTimeout time.Duration
	// Models describes the models in use, recorded with the run.
	Models string

	// HistoryCaseTimeout bounds the skill's session of one case of an eval
	// from a repository's history (history.go), and CheckTimeout one check
	// of it. Defaults: 2 hours and 90 minutes. Poll is how often a waiting
	// eval looks at its sessions; default 500ms.
	HistoryCaseTimeout time.Duration
	CheckTimeout       time.Duration
	Poll               time.Duration

	// mu guards the runs whose cases run concurrently; confirm serializes
	// confirmations.
	mu      sync.Mutex
	confirm sync.Mutex
}

// Start begins an eval in the background and returns its run ID. It
// implements dashboard.Evaluator.
func (r *Runner) Start(ctx context.Context, skill, draftID, author string) (string, error) {
	return r.StartOn(ctx, skill, draftID, author, "")
}

// StartOn is Start with every case's session on the named engine (empty is
// what settings/agents says). It implements dashboard.EngineEvaluator.
func (r *Runner) StartOn(ctx context.Context, skill, draftID, author, engine string) (string, error) {
	cases, err := Cases(r.FS, skill)
	if err != nil {
		return "", err
	}
	run := &store.EvalRun{Skill: skill, DraftID: draftID, Status: "running", Author: author, Models: r.Models}
	if err := r.Store.PutEvalRun(ctx, run); err != nil {
		return "", err
	}
	go func() {
		// The eval outlives the request that started it.
		if _, err := r.finish(context.WithoutCancel(ctx), run, cases, author, engine); err != nil && r.Log != nil {
			r.Log.Error("eval failed", "skill", skill, "run", run.ID, "err", err)
		}
	}()
	return run.ID, nil
}

// HasFixtures reports whether a skill has eval fixtures.
func (r *Runner) HasFixtures(skill string) bool {
	_, err := Cases(r.FS, skill)
	return err == nil
}

// Run evaluates a skill and waits for the result. The engine's workers must
// be running.
func (r *Runner) Run(ctx context.Context, skill, draftID, author string) (*store.EvalRun, error) {
	return r.RunOn(ctx, skill, draftID, author, "")
}

// RunOn is Run with every case's session on the named engine.
func (r *Runner) RunOn(ctx context.Context, skill, draftID, author, engine string) (*store.EvalRun, error) {
	cases, err := Cases(r.FS, skill)
	if err != nil {
		return nil, err
	}
	run := &store.EvalRun{Skill: skill, DraftID: draftID, Status: "running", Author: author, Models: r.Models}
	if err := r.Store.PutEvalRun(ctx, run); err != nil {
		return nil, err
	}
	return r.finish(ctx, run, cases, author, engine)
}

func (r *Runner) finish(ctx context.Context, run *store.EvalRun, cases []Case, author, engine string) (*store.EvalRun, error) {
	timeout := r.CaseTimeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	passed := 0
	var firstErr error
	for _, c := range cases {
		res := r.runCase(ctx, c, run.DraftID, author, engine, timeout)
		if res.Passed {
			passed++
		}
		run.Cases = append(run.Cases, res)
		run.CostUSD += res.CostUSD
		run.PassRate = float64(passed) / float64(len(cases))
		// Saved after every case, so the dashboard shows progress.
		if err := r.Store.PutEvalRun(ctx, run); err != nil && firstErr == nil {
			firstErr = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	run.Status, run.Ended = "done", time.Now().UTC()
	if ctx.Err() != nil {
		run.Status = "failed"
		firstErr = errors.Join(firstErr, ctx.Err())
	}
	if err := r.Store.PutEvalRun(context.WithoutCancel(ctx), run); err != nil && firstErr == nil {
		firstErr = err
	}
	return run, firstErr
}

func (r *Runner) runCase(ctx context.Context, c Case, draftID, author, engine string, timeout time.Duration) store.EvalCase {
	out := store.EvalCase{Name: c.Name, Similarity: -1}
	inputs := map[string]string{"KOJO_FIXTURE": c.Skill + "/" + c.Name}
	if c.References {
		inputs["KOJO_FIXTURE_REFERENCES"] = c.Skill + "/" + c.Name + "/" + referencesDir
	}
	for k, v := range c.Inputs {
		inputs[k] = v
	}
	ses, err := r.Engine.Submit(ctx, store.Request{Surface: "eval", Kind: store.KindEval, Skill: c.Skill, Text: c.Task,
		Title: "Eval: " + c.Skill + "/" + c.Name, Number: c.Number, IsPR: c.IsPR(), DryRun: true, DraftID: draftID,
		Inputs: inputs, Engine: engine, Actor: store.Actor{ID: author, Trusted: true}})
	if err != nil {
		out.Detail = err.Error()
		return out
	}
	out.SessionID = ses.ID
	deadline := time.After(timeout)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		cur, err := r.Store.GetSession(ctx, ses.ID)
		if err != nil {
			out.Detail = err.Error()
			return out
		}
		if cur.Status.Terminal() {
			out.CostUSD = cur.CostUSD
			out.Attempts = attempts(ctx, r.Store, cur.ID)
			if cur.Result != nil {
				out.Passed = cur.Status == store.SessionSucceeded && cur.Result.Passed
				if c.Reference != "" {
					out.Similarity = Similarity(cur.Result.Diff, c.Reference)
				}
			}
			if !out.Passed {
				out.Detail = firstNonEmpty(cur.Error, "the goal critic did not accept the result")
				if cur.Result != nil && cur.Result.Report != "" {
					out.Detail += "\n" + cur.Result.Report
				}
			}
			return out
		}
		select {
		case <-ctx.Done():
			out.Detail = ctx.Err().Error()
			return out
		case <-deadline:
			_ = r.Store.RequestCancel(context.WithoutCancel(ctx), ses.ID)
			out.Detail = fmt.Sprintf("timed out after %s", timeout)
			return out
		case <-tick.C:
		}
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// attempts counts the critic's verdicts of a session: one per attempt.
func attempts(ctx context.Context, st store.Store, sessionID string) int {
	steps, err := st.ListSteps(ctx, sessionID)
	if err != nil {
		return 0
	}
	n := 0
	for _, s := range steps {
		if s.Kind == store.StepCritic {
			n++
		}
	}
	return n
}

// Similarity compares two unified diffs by the lines they add and remove:
// the share of changed lines the two have in common (Jaccard), 0 to 1.
func Similarity(got, want string) float64 {
	a, b := changedLines(got), changedLines(want)
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	common := 0
	for l := range a {
		if b[l] {
			common++
		}
	}
	union := len(a) + len(b) - common
	if union == 0 {
		return 0
	}
	return float64(common) / float64(union)
}

func changedLines(diff string) map[string]bool {
	out := map[string]bool{}
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---") {
			continue
		}
		if strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-") {
			if t := l[:1] + strings.TrimSpace(l[1:]); len(t) > 1 {
				out[t] = true
			}
		}
	}
	return out
}
