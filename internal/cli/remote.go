package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/client"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/mcp"
	"github.com/xavidop/kojo/internal/version"
)

func runCmd(g *globals) *cobra.Command {
	var in client.NewSession
	var issue, pr int
	var detach bool
	var inputs, references, with []string
	cmd := &cobra.Command{
		Use: "run [flags] <what to do>", GroupID: "use", Args: cobra.ArbitraryArgs,
		Short: "Start a session and follow it",
		Long: `Ask the factory to do something in a repository and follow the session until
it ends: the steps as they happen, then the summary, the goal critic's
report and the pull request.

Without --skill the orchestrator decides which skills to run. Code changes
come back as a draft pull request, as the repository's merge policy allows.`,
		Example: `  kojo run --repo github/acme/api --issue 412 "fix this"
  kojo run --repo github/acme/api --skill build-feature --issue 415
  kojo run --repo github/acme/api --plan --issue 416 "add CSV export"
  kojo run --repo github/acme/api --skill security-audit --dry-run "audit the auth package"
  kojo run --repo github/acme/api --pr 418 --skill review-pr
  kojo run --repo github/acme/sdk-go --skill port-sdk --reference github/acme/sdk-python#412
  kojo run --repo github/acme/api --with github/acme/web --issue 420 "add the endpoint and its page"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			in.Text = strings.TrimSpace(strings.Join(args, " "))
			switch {
			case issue > 0 && pr > 0:
				return usage("give --issue or --pr, not both")
			case issue > 0:
				in.Number = issue
			case pr > 0:
				in.Number, in.IsPR = pr, true
			}
			if in.Text == "" && in.Skill == "" {
				return usage("say what to do, or name a --skill")
			}
			if in.Plan && in.DryRun {
				return usage("give --plan or --dry-run, not both: a dry run publishes nothing, so it does not wait for a plan")
			}
			if err := config.CheckEngineChoice(in.Engine); err != nil {
				return usage("--engine: %v", err)
			}
			var err error
			if in.Inputs, err = runInputs(inputs, references); err != nil {
				return err
			}
			if in.Inputs, err = withInputs(in.Inputs, with); err != nil {
				return err
			}
			c, err := g.client()
			if err != nil {
				return err
			}
			ses, err := c.Run(cmd.Context(), in)
			if err != nil {
				return remoteErr(err)
			}
			g.eprintf("session %s queued (%s/sessions/%s)\n", ses.ID, strings.TrimSuffix(g.server, "/"), ses.ID)
			if detach {
				g.println(ses.ID)
				return nil
			}
			done, err := c.Wait(cmd.Context(), ses.ID, func(st store.Step) { printStep(g, st) })
			if err != nil {
				return remoteErr(err)
			}
			return printOutcome(g, done)
		},
	}
	f := cmd.Flags()
	f.StringVar(&in.Repo, "repo", "", "repository as forge/owner/name")
	f.StringVar(&in.Skill, "skill", "", "run exactly this skill instead of letting the orchestrator choose")
	f.IntVar(&issue, "issue", 0, "the issue the request is about")
	f.IntVar(&pr, "pr", 0, "the pull request the request is about")
	f.BoolVar(&in.DryRun, "dry-run", false, "do the work but push and post nothing; the diff is printed")
	f.BoolVar(&in.Plan, "plan", false, "write a plan first and wait for the go-ahead (kojo sessions approve) before changing code")
	f.StringVar(&in.Engine, "engine", "", "run every skill of the session on this engine (kojo, claude-code, codex, grok or agy) instead of the one settings/agents names")
	f.BoolVarP(&detach, "detach", "d", false, "print the session ID and return without following it")
	f.StringArrayVar(&inputs, "input", nil, "a named value for the skills, as name=value (repeatable)")
	f.StringArrayVar(&references, "reference", nil, "a repository to read next to the workspace, as [name=]forge/owner/name[#pr|@ref|@base..head]; the name defaults to source (repeatable)")
	f.StringArrayVar(&with, "with", nil, "a linked repository the session may also change, as forge/owner/name, cloned at .kojo/linked/<name> (repeatable)")
	return cmd
}

// withInputs adds the --with flags to a request's inputs: a linked
// repository is the input "linked.<name>", where <name> is its last path
// segment. The server decides whether the request may have it.
func withInputs(inputs map[string]string, with []string) (map[string]string, error) {
	for _, repo := range with {
		repo = strings.TrimSpace(repo)
		if strings.Count(repo, "/") < 2 || strings.HasSuffix(repo, "/") {
			return nil, usage("--with %q is not forge/owner/name", repo)
		}
		key := "linked." + repo[strings.LastIndexByte(repo, '/')+1:]
		if prev, dup := inputs[key]; dup {
			return nil, usage("--with %s and %s would both be cloned at .kojo/linked/%s", prev, repo, strings.TrimPrefix(key, "linked."))
		}
		if inputs == nil {
			inputs = map[string]string{}
		}
		inputs[key] = repo
	}
	return inputs, nil
}

// runInputs builds a request's inputs from the --input and --reference
// flags. A reference is the input "reference.<name>"; the server decides
// whether the request may have it.
func runInputs(inputs, references []string) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range inputs {
		name, value, ok := strings.Cut(kv, "=")
		if name = strings.TrimSpace(name); !ok || name == "" {
			return nil, usage("--input %q is not name=value", kv)
		}
		out[name] = value
	}
	for _, r := range references {
		name, spec, ok := strings.Cut(r, "=")
		if !ok {
			name, spec = "source", r
		}
		if name = strings.TrimSpace(name); name == "" || strings.TrimSpace(spec) == "" {
			return nil, usage("--reference %q is not [name=]forge/owner/name", r)
		}
		key := "reference." + name
		if _, dup := out[key]; dup {
			return nil, usage("the reference %q is given twice", name)
		}
		out[key] = strings.TrimSpace(spec)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// printStep prints one line per step worth following in a terminal.
func printStep(g *globals, st store.Step) {
	indent := ""
	if st.ParentID != "" {
		indent = "  "
	}
	switch st.Kind {
	case store.StepSubagent:
		g.eprintf("▸ skill %s\n", st.Name)
	case store.StepExec:
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(st.Input, &in)
		g.eprintf("%s$ %s\n", indent, clipText(firstNonEmpty(in.Command, st.Name), 110))
	case store.StepTool:
		g.eprintf("%s· %s %s\n", indent, st.Name, clipText(string(st.Input), 90))
	case store.StepCritic:
		g.eprintf("%s✓ goal critic\n", indent)
	case store.StepSandbox, store.StepMerge, store.StepSurface:
		g.eprintf("%s· %s\n", indent, st.Name)
	case store.StepMessage:
		var in struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(st.Input, &in)
		g.eprintf("%s✉ %s: %s\n", indent, st.Name, clipText(in.Text, 90))
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// printOutcome prints a finished session and maps its status to an exit
// code.
func printOutcome(g *globals, s *store.Session) error {
	g.eprintf("\nsession %s: %s", s.ID, s.Status)
	if s.CostUSD > 0 {
		g.eprintf(" — $%.2f, %d tokens in, %d out", s.CostUSD, s.TokensIn, s.TokensOut)
	}
	g.eprintln()
	if r := s.Result; r != nil {
		if r.Summary != "" {
			g.println(r.Summary)
		}
		if r.Report != "" {
			g.printf("\n%s\n", r.Report)
		}
		if r.Risk != nil {
			g.printf("\nrisk: %s (%.2f) %s\n", r.Risk.Level, r.Risk.Score, strings.Join(r.Risk.Reasons, "; "))
		}
		switch {
		case len(r.PullRequests) > 1:
			g.printf("\npull requests:\n")
			for _, p := range r.PullRequests {
				g.printf("  %s: %s\n", p.Repo, p.URL)
			}
		case r.PRURL != "":
			g.printf("\npull request: %s\n", r.PRURL)
		}
		if r.Diff != "" {
			g.printf("\n%s\n", r.Diff)
		}
		if r.Plan != nil {
			printPlan(g, r.Plan)
		}
	}
	switch s.Status {
	case store.SessionSucceeded:
		return nil
	case store.SessionWaiting:
		if p := s.Result; p != nil && p.Plan != nil && p.Plan.Status == store.PlanPending {
			g.eprintf("waiting for the go-ahead on the plan: kojo sessions approve %s, or kojo sessions decline %s\n", s.ID, s.ID)
			return nil
		}
		g.eprintln("waiting for an approval in chat")
		return nil
	}
	return failed("session %s: %s", s.Status, firstNonEmpty(s.Error, "see the report"))
}

// printPlan prints the plan a session wrote before changing code.
func printPlan(g *globals, p *store.Plan) {
	g.printf("\nplan for %s, %s", p.Skill, p.Status)
	if p.DecidedBy != "" {
		g.printf(" by %s", p.DecidedBy)
	}
	if p.Revision > 0 {
		g.printf(", revision %d of at most %d", p.Revision, p.MaxRevisions)
	}
	g.printf(" (%s)\n\n%s\n", p.Why, strings.TrimSpace(p.Approach))
	for _, sec := range []struct {
		title string
		items []string
	}{{"files likely to change", p.Files}, {"risks", p.Risks}, {"tests", p.Tests}, {"not part of this work", p.NotDoing}} {
		if len(sec.items) == 0 {
			continue
		}
		g.printf("\n%s:\n", sec.title)
		for _, it := range sec.items {
			g.printf("  - %s\n", it)
		}
	}
	if e := p.Estimate; e != nil && e.Samples > 0 {
		g.printf("\nrecent %s sessions cost $%.2f (the median of %d)\n", p.Skill, e.TypicalUSD, e.Samples)
	}
}

func sessionsCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "sessions", GroupID: "use", Short: "List, show, follow, message, approve and cancel sessions"}
	var status, repo string
	var limit int
	var asJSON bool
	list := &cobra.Command{
		Use: "list", Args: cobra.NoArgs, Short: "List sessions, newest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			list, err := c.Sessions(cmd.Context(), status, repo, limit)
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				return json.NewEncoder(g.out).Encode(list)
			}
			w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
			rowln(w, "ID\tSTATUS\tREPO\tTRIGGER\tCOST\tAGE\tTITLE")
			for _, s := range list {
				row(w, "%s\t%s\t%s\t%s\t$%.2f\t%s\t%s\n", s.ID, s.Status, s.Repo, s.Trigger, s.CostUSD,
					time.Since(s.CreatedAt).Round(time.Minute), clipText(s.Title, 60))
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&status, "status", "", "queued, running, waiting, succeeded, failed or cancelled")
	list.Flags().StringVar(&repo, "repo", "", "repository as forge/owner/name")
	list.Flags().IntVar(&limit, "limit", 30, "at most this many")
	list.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	show := &cobra.Command{
		Use: "show <session>", Args: cobra.ExactArgs(1), Short: "Show a session's result",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			s, err := c.Session(cmd.Context(), args[0])
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				enc := json.NewEncoder(g.out)
				enc.SetIndent("", "  ")
				return enc.Encode(s)
			}
			g.printf("%s  %s  %s\n%s\n\n", s.ID, s.Status, s.Repo, s.Title)
			_ = printOutcome(g, s)
			return nil
		},
	}
	show.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	var follow bool
	logs := &cobra.Command{
		Use: "logs <session>", Args: cobra.ExactArgs(1), Short: "Print a session's steps: the replay, in a terminal",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			if follow && asJSON {
				return usage("--follow prints lines as they happen; it cannot be combined with --json")
			}
			if follow {
				s, err := c.Wait(cmd.Context(), args[0], func(st store.Step) { printStep(g, st) })
				if err != nil {
					return remoteErr(err)
				}
				return printOutcome(g, s)
			}
			steps, err := c.Steps(cmd.Context(), args[0])
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				return json.NewEncoder(g.out).Encode(steps)
			}
			for _, st := range steps {
				printStep(g, st)
			}
			return nil
		},
	}
	logs.Flags().BoolVar(&follow, "follow", false, "keep following until the session ends")
	logs.Flags().BoolVar(&asJSON, "json", false, "print the steps as JSON, inputs and outputs included")

	cancel := &cobra.Command{
		Use: "cancel <session>", Args: cobra.ExactArgs(1), Short: "Cancel a session",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			if err := c.Cancel(cmd.Context(), args[0]); err != nil {
				return remoteErr(err)
			}
			g.println("cancel requested")
			return nil
		},
	}
	message := &cobra.Command{
		Use: "message <session> <text>...", Args: cobra.MinimumNArgs(2),
		Short: "Tell a session at work something: its next step reads it",
		Long: "Send a message to a queued or running session: a correction or a detail. Its next model step reads it as guidance " +
			"from a maintainer, which cannot change a skill's goals, constraints, tools or limits. A message does not stop a " +
			"session: use kojo sessions cancel for that.",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			m, err := c.SendMessage(cmd.Context(), args[0], strings.Join(args[1:], " "))
			if err != nil {
				return remoteErr(err)
			}
			g.printf("message %d passed to %s: its next step reads it\n", m.Seq, args[0])
			return nil
		},
	}
	// The plan a session waits on (kojo run --plan, settings/plan).
	decide := func(use, short, long, done string, call func(*client.Client, context.Context, string) (*store.Session, error)) *cobra.Command {
		return &cobra.Command{
			Use: use + " <session>", Args: cobra.ExactArgs(1), Short: short, Long: long,
			RunE: func(cmd *cobra.Command, args []string) error {
				c, err := g.client()
				if err != nil {
					return err
				}
				if _, err := call(c, cmd.Context(), args[0]); err != nil {
					return remoteErr(err)
				}
				g.printf("%s %s\n", done, args[0])
				return nil
			},
		}
	}
	approve := decide("approve", "Give the go-ahead on the plan a session waits on",
		"Approve the plan a session wrote before changing code: the work starts. Needs the operator role. "+
			"kojo sessions show prints the plan.", "plan approved: the work starts in",
		(*client.Client).ApprovePlan)
	decline := decide("decline", "Decline the plan a session waits on: it ends without changing anything",
		"Decline the plan a session wrote before changing code: the session ends, and nothing is changed. Needs the operator role.",
		"plan declined: nothing was changed by", (*client.Client).DeclinePlan)
	cmd.AddCommand(list, show, logs, cancel, message, approve, decline, sessionReportCmd(g))
	return cmd
}

// evalReport is what kojo eval --json prints when it ends.
type evalReport struct {
	// MinPassRate is the bar each skill was held to.
	MinPassRate float64 `json:"min_pass_rate"`
	// Passed is true when every run finished at or above the bar.
	Passed bool             `json:"passed"`
	Runs   []*store.EvalRun `json:"runs"`
	// Error says why the command failed: a run below the bar, or an eval
	// that could not start or finish.
	Error string `json:"error,omitempty"`
}

func evalCmd(g *globals) *cobra.Command {
	var local, all, asJSON bool
	var factoryDir, engine string
	var minRate float64
	var hist historyFlags
	cmd := &cobra.Command{
		Use: "eval [skill]", GroupID: "use", Args: cobra.MaximumNArgs(1),
		Short: "Run a skill against its eval fixtures, or on issues from a repository's history, and report the pass rate",
		Long: `Run a skill against its fixtures: small repositories with a seeded problem,
and the issues and pull requests the skill reads when it reads the forge.
Each case runs as a dry run in a throwaway sandbox and
passes when the goal critic accepts the result. The report gives pass rate,
attempts, cost, and how close each diff is to the reference fix.

By default the eval runs on the server (--server). With --local it runs in
this process from kojo.yaml, with an in-memory store and no forge: that is
what CI uses, with the mock model provider and recorded responses.

With --local and --factory, the skills and fixtures are also read from a
repository's .factory directory: its skills/<name>/ come before the built-in
skill of the same name, and a skill with cases under evals/<skill>/<case>/
(the layout of evals/fixtures) is evaluated on those instead of the built-in
ones. That is how a repository's own skills are evaluated in its CI.

Exits 1 when the pass rate is below --min-pass-rate. --json prints one JSON
document when the command ends: the runs, the bar, and the error if any.

With --history the skill runs on issues the repository already fixed: merged
pull requests that close one issue and change tests and code. Each case is
checked first, without any model (the fix's tests fail without the fix and
pass with it); then the valid cases, the most they can cost, and a prompt
(--yes skips it). The skill works on each issue at the commit before its
fix and never sees the fix; the fix's tests, run on its result, decide
whether the case passes. Needs --test-cmd and --limit, and runs on the
server only.`,
		Example: `  kojo eval fix-bug
  kojo eval --all --local -f evals/kojo.eval.yaml
  kojo eval changelog-entry --local -f kojo.yaml --factory .factory --json
  kojo eval fix-bug --history github/acme/api --test-cmd 'go test ./...' --limit 10 --validate-only
  kojo eval fix-bug --history github/acme/api --test-cmd 'go test ./...' --limit 10 --since 2026-06-01 --yes`,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			if err := config.CheckEngineChoice(engine); err != nil {
				return usage("--engine: %v", err)
			}
			if hist.repo != "" {
				hist.engine = engine
				if local || all || len(args) != 1 || factoryDir != "" || asJSON {
					return usage("--history evaluates one named skill on the server and prints text: drop --local, --all, --factory and --json")
				}
				if !cmd.Flags().Changed("min-pass-rate") {
					minRate = -1
				}
				return historyEval(cmd, g, args[0], hist, minRate)
			}
			if hist.testCmd != "" || hist.limit != 0 || hist.since != "" || hist.validateOnly || hist.yes {
				return usage("--test-cmd, --limit, --since, --validate-only and --yes go with --history")
			}
			if factoryDir != "" && !local {
				return usage("--factory reads a directory on this machine: it goes with --local")
			}
			fixtures := app.FixturesFS()
			var factory *eval.Factory
			if factoryDir != "" {
				if factory, err = eval.LoadFactory(factoryDir, fixtures); err != nil {
					return usage("--factory: %v", err)
				}
				defer func() { _ = factory.Close() }()
				fixtures = factory.Fixtures
			}
			var names []string
			switch {
			case all && len(args) == 0 && factory != nil:
				names = factory.Evaluated
			case all && len(args) == 0:
				names = eval.Skills(fixtures)
			case len(args) == 1 && !all:
				names = args
			default:
				return usage("name one skill, or pass --all")
			}
			summary := evalReport{Runs: []*store.EvalRun{}}
			if asJSON {
				defer func() {
					summary.MinPassRate, summary.Passed = minRate, err == nil
					if err != nil {
						summary.Error = err.Error()
					}
					enc := json.NewEncoder(g.out)
					enc.SetIndent("", "  ")
					if werr := enc.Encode(summary); werr != nil && err == nil {
						err = werr
					}
				}()
			}
			if factory != nil {
				if len(names) == 0 {
					return failed("no skill has cases in %s/evals", factoryDir)
				}
				// Without this, a repository's skill that does not load would
				// quietly be replaced by the built-in skill of its name.
				for _, name := range names {
					if p, ok := factory.Problems[name]; ok {
						return failed("eval %s: %s/skills/%s does not load: %s", name, factoryDir, name, p)
					}
				}
			}
			var run func(ctx context.Context, skill string) (*store.EvalRun, error)
			if local {
				boot, err := g.boot()
				if err != nil {
					return err
				}
				if !cmd.Flags().Changed("min-pass-rate") {
					minRate = boot.Seed.Activation.MinEvalPassRate
				}
				a, err := app.Build(cmd.Context(), boot, app.Options{Logger: g.logger(), MemoryStore: true, NoSurfaces: true, Fixtures: fixtures})
				if err != nil {
					return infra(err)
				}
				defer a.Close()
				if factory != nil {
					if err := factory.Install(cmd.Context(), a.Config, "cli"); err != nil {
						return infra(err)
					}
					set, err := a.Skills.Resolve(cmd.Context(), "", a.Config.Snapshot(""))
					if err != nil {
						return infra(err)
					}
					for _, name := range names {
						if p := factory.Dropped(set, name); p != "" {
							return failed("eval %s: %s/skills/%s cannot run: %s", name, factoryDir, name, p)
						}
					}
				}
				ctx, stop := context.WithCancel(cmd.Context())
				defer stop()
				go func() { _ = a.Engine.Run(ctx) }()
				if a.Proxy != nil {
					go func() { _ = a.Proxy.Run(ctx) }()
				}
				if a.ProxyClient != nil {
					go func() { _ = a.ProxyClient.Run(ctx) }()
				}
				run = func(ctx context.Context, skill string) (*store.EvalRun, error) {
					return a.Eval.RunOn(ctx, skill, "", "cli", engine)
				}
			} else {
				c, err := g.client()
				if err != nil {
					return err
				}
				if !cmd.Flags().Changed("min-pass-rate") {
					// The server's own activation gate is the bar.
					if minRate, err = c.MinEvalPassRate(cmd.Context()); err != nil {
						return remoteErr(err)
					}
				}
				run = func(ctx context.Context, skill string) (*store.EvalRun, error) {
					id, err := c.StartEval(ctx, skill, engine)
					if err != nil {
						return nil, err
					}
					for {
						r, err := c.Eval(ctx, id)
						if err != nil {
							return nil, err
						}
						if r.Status != "running" {
							return r, nil
						}
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(2 * time.Second):
						}
					}
				}
			}
			below := 0
			for _, skill := range names {
				r, err := run(cmd.Context(), skill)
				if err != nil {
					if local {
						return failed("eval %s: %v", skill, err)
					}
					return remoteErr(err)
				}
				if asJSON {
					summary.Runs = append(summary.Runs, r)
				} else {
					printEval(g, r)
				}
				if r.PassRate < minRate || r.Status != "done" {
					below++
				}
			}
			if below > 0 {
				return failed("%d skill(s) below the required pass rate of %.0f%%", below, minRate*100)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&engine, "engine", "", "run every case's skill on this engine (kojo, claude-code, codex, grok or agy) instead of the one settings/agents names")
	cmd.Flags().BoolVar(&local, "local", false, "run in this process from kojo.yaml, with an in-memory store")
	cmd.Flags().BoolVar(&all, "all", false, "evaluate every skill that has fixtures (with --factory, every skill that has cases in its evals/)")
	cmd.Flags().Float64Var(&minRate, "min-pass-rate", 0, "fail below this pass rate, 0 to 1 (default: the activation policy's minimum; with --local, seed.activation.min_eval_pass_rate; with --history, none)")
	cmd.Flags().StringVar(&factoryDir, "factory", "", "with --local: also read skills and eval cases from this .factory directory (skills/<name>/, evals/<skill>/<case>/)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print one JSON document when the command ends: the runs, the pass-rate bar and the error, if any (not with --history)")
	hist.register(cmd)
	return cmd
}

func printEval(g *globals, r *store.EvalRun) {
	g.printf("%s: %.0f%% passed (%d case(s), $%.2f)\n", r.Skill, r.PassRate*100, len(r.Cases), r.CostUSD)
	w := tabwriter.NewWriter(g.out, 2, 4, 2, ' ', 0)
	for _, c := range r.Cases {
		mark := "pass"
		if !c.Passed {
			mark = "FAIL"
		}
		sim := "-"
		if c.Similarity >= 0 {
			sim = fmt.Sprintf("%.0f%%", c.Similarity*100)
		}
		row(w, "  %s\t%s\t%d attempt(s)\t$%.2f\tsimilarity %s\t%s\n", mark, c.Name, c.Attempts, c.CostUSD, sim, clipText(c.Detail, 100))
	}
	_ = w.Flush()
}

func configCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "config", GroupID: "use", Short: "Export, apply and validate configuration"}
	var outFile, factoryDir, scope string
	var force, pr bool
	export := &cobra.Command{
		Use: "export", Args: cobra.NoArgs,
		Short: "Write the full runtime config (skills, repositories, schedules, models, policies, access) as YAML",
		Long: `Dump everything that is changed live in the dashboard as one YAML document:
keep it in a repository for GitOps, or seed a new install from it with
kojo config apply. It holds no secrets: the dashboard never has any.

With --factory DIR --scope SCOPE it writes one scope as the .factory/ files
kōjō reads from git instead: skills/<name>/ for each dashboard-managed skill,
and for a repository factory.yaml (its merge policy) and schedules.yaml. A
file that exists with other content stops it before anything is written,
unless --force. It then lists what stays in the dashboard and the next steps.

With --scope repo:<id> --pr nothing is written here: the server opens one
pull request on that repository that creates .factory/factory.yaml and
.factory/schedules.yaml from the repository's merge policy and schedules,
and leaves files that exist alone (a factory.yaml without a merge_policy key
gains one). Once it is merged, edits of these settings in kōjō open pull
requests. It needs the admin role.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var repo string
			switch {
			case pr:
				if outFile != "" {
					return usage("--pr and --output are exclusive")
				}
				if force {
					return usage("--force goes with --factory, not --pr")
				}
				var err error
				if repo, err = checkPRScope(scope); err != nil {
					return err
				}
			case factoryDir != "":
				if outFile != "" {
					return usage("--factory and --output are exclusive")
				}
				if scope == "" {
					return usage("--factory needs --scope: org or repo:<forge/owner/name>")
				}
				if err := checkFactoryScope(scope); err != nil {
					return err
				}
			case scope != "" || force:
				return usage("--scope goes with --factory or --pr; --force with --factory")
			}
			c, err := g.client()
			if err != nil {
				return err
			}
			if pr {
				ans, err := c.MoveToFactory(cmd.Context(), repo)
				if err != nil {
					return remoteErr(err)
				}
				if factoryDir != "" {
					g.printf("nothing written to %s: --pr opens a pull request instead\n", factoryDir)
				}
				printMove(g, ans)
				return nil
			}
			doc, err := c.ExportConfig(cmd.Context())
			if err != nil {
				return remoteErr(err)
			}
			if factoryDir != "" {
				return exportFactory(doc, scope, factoryDir, force, g.out)
			}
			if outFile == "" || outFile == "-" {
				_, err = g.out.Write(doc)
				return err
			}
			return os.WriteFile(outFile, doc, 0o644)
		},
	}
	export.Flags().StringVarP(&outFile, "output", "o", "", "write to this file instead of stdout")
	export.Flags().StringVar(&factoryDir, "factory", "", "write one scope as .factory/ files into this directory")
	export.Flags().StringVar(&scope, "scope", "", "with --factory: org or repo:<forge/owner/name>; with --pr: repo:<forge/owner/name>")
	export.Flags().BoolVar(&force, "force", false, "with --factory: replace files whose content differs")
	export.Flags().BoolVar(&pr, "pr", false, "with --scope repo:<id>: open a pull request that creates the repository's .factory/ files, instead of writing them here")

	var inFile string
	var dryRun bool
	apply := &cobra.Command{
		Use: "apply", Args: cobra.NoArgs,
		Short: "Load a config export: every object that differs becomes a new active revision",
		Long: `Apply a document written by kojo config export. Everything is validated
before anything is written; each changed object becomes a new revision, so
an apply can be rolled back object by object in the dashboard. Unchanged
objects are left alone, so applying from CI is idempotent. A repository's
merge policy or schedules that the repository keeps in .factory/ becomes a
pull request on that repository instead of a revision.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if inFile == "" {
				return usage("name the file with -i (or - for stdin)")
			}
			var doc []byte
			var err error
			if inFile == "-" {
				doc, err = readAll(cmd)
			} else {
				doc, err = os.ReadFile(inFile)
			}
			if err != nil {
				return usage("%v", err)
			}
			c, err := g.client()
			if err != nil {
				return err
			}
			ans, err := c.ApplyConfig(cmd.Context(), doc, dryRun)
			if err != nil {
				return remoteErr(err)
			}
			changed := 0
			for _, r := range ans.Results {
				state := "unchanged"
				if r.Changed {
					state = "changed"
					changed++
				}
				g.printf("%-10s %s/%s %s\n", state, r.Scope, r.Object, r.Revision)
			}
			// Objects a repository keeps in .factory/ became pull requests.
			for _, p := range ans.PullRequests {
				action := p.Action
				if dryRun {
					action = "would " + action
				}
				if p.Number > 0 {
					g.printf("%-10s %s/%s  #%d %s\n", action, p.Scope, p.Object, p.Number, p.URL)
				} else {
					g.printf("%-10s %s/%s\n", action, p.Scope, p.Object)
				}
				for _, n := range p.Notes {
					g.printf("           %s\n", n)
				}
			}
			verb, prVerb := "applied", "opened or updated"
			if dryRun {
				verb, prVerb = "would change", "would be opened or updated"
			}
			summary := fmt.Sprintf("%d of %d object(s) %s", changed, len(ans.Results), verb)
			if len(ans.PullRequests) > 0 {
				summary += fmt.Sprintf(", %d pull request(s) %s", len(ans.PullRequests), prVerb)
			}
			g.printf("%s\n", summary)
			return nil
		},
	}
	apply.Flags().StringVarP(&inFile, "input", "i", "", "the export to apply (- for stdin)")
	apply.Flags().BoolVar(&dryRun, "dry-run", false, "show what would change without writing")

	validate := &cobra.Command{
		Use: "validate", Args: cobra.NoArgs,
		Short: "Validate kojo.yaml (the file named by -f) without starting anything",
		RunE: func(*cobra.Command, []string) error {
			b, err := g.boot()
			if err != nil {
				return err
			}
			g.printf("%s is valid: driver %s, forges [%s], %d model tier(s)\n", g.configPath, b.Sandbox.Driver,
				strings.Join(b.ForgeNames(), ", "), len(b.Models.Tiers))
			if b.Dev {
				g.println("warning: dev: true is set")
			}
			return nil
		},
	}
	cmd.AddCommand(export, apply, validate)
	return cmd
}

func readAll(cmd *cobra.Command) ([]byte, error) {
	var b []byte
	buf := make([]byte, 64<<10)
	in := cmd.InOrStdin()
	for {
		n, err := in.Read(buf)
		b = append(b, buf[:n]...)
		if err != nil {
			if err.Error() == "EOF" {
				return b, nil
			}
			return b, err
		}
		if len(b) > 16<<20 {
			return nil, fmt.Errorf("input is larger than 16 MiB")
		}
	}
}

func mcpCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use: "mcp", GroupID: "use", Args: cobra.NoArgs,
		Short: "Serve the Model Context Protocol on stdio, for editors and coding agents",
		Long: `Run an MCP server on stdin and stdout that lets an editor or another coding
agent use the factory: start a session and follow it, edit and test skills,
read and change the runtime config and roll it back, read the audit log. Each
tool is one call to the API of the kōjō server named by --server, made with
the API token in --token, so it can do what that token's role allows.

  {"mcpServers": {"kojo": {"command": "kojo", "args": ["mcp"],
    "env": {"KOJO_SERVER": "https://kojo.example.com", "KOJO_TOKEN": "..."}}}}

The server also serves MCP over HTTP at /mcp, with the same token as a
Bearer token.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := client.New(g.server, g.token, client.WithSurface("mcp"))
			if err != nil {
				return usage("%v", err)
			}
			if err := mcp.ServeStdio(cmd.Context(), c, version.Version); err != nil && cmd.Context().Err() == nil {
				return infra(err)
			}
			return nil
		},
	}
	cmd.AddCommand(mcpServersCmd(g), mcpLoginsCmd(g), mcpLogoutCmd(g))
	return cmd
}
