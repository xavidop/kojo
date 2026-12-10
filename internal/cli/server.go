package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/postgres"
	"github.com/xavidop/kojo/schemas"
)

func serveCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use: "serve", GroupID: "run", Args: cobra.NoArgs,
		Short: "Run the server: dashboard, API, webhooks, workers and scheduler",
		Long: `Run kōjō: the dashboard and its API, the forge webhooks, the chat surfaces,
the MCP endpoint, the session workers and the scheduler, all in one process.
Pending database migrations are applied at start.

Several replicas can run against one database: sessions are claimed with
row locks, and one replica at a time leads the scheduler.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			boot, err := g.boot()
			if err != nil {
				return err
			}
			a, err := app.Build(cmd.Context(), boot, app.Options{Logger: g.logger(), Migrate: true})
			if err != nil {
				return infra(err)
			}
			defer a.Close()
			if err := a.Serve(cmd.Context()); err != nil {
				return infra(err)
			}
			return nil
		},
	}
}

func proxyCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use: "proxy", GroupID: "run", Args: cobra.NoArgs,
		Short: "Run kojo-proxy on its own: the sandboxes' egress and credential proxy",
		Long: `Run kojo-proxy as its own process (on Kubernetes, its own Deployment). Every
sandbox's traffic goes through it: destinations outside the sandbox's
allowlist are refused, and credentials are set on requests to allowlisted
hosts so sandboxes only ever hold placeholders.

It needs sandbox.proxy.mode: remote with an admin_token; the core drives it
through the admin API on sandbox.proxy.admin_listen. Run several replicas for
availability: each answers /readyz on the admin listener once a kōjō server
has sent it the sandbox policies, or once sandbox.proxy.sync_timeout has
passed.

It reads sandbox.proxy and nothing else, so its file may hold that section
alone, without kōjō's database URL and other credentials.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			boot, err := config.LoadProxy(g.configPath)
			if err != nil {
				return &exitError{ExitUsage, err}
			}
			if boot.Sandbox.Proxy.Mode != "remote" {
				return usage("kojo proxy needs sandbox.proxy.mode: remote (with embedded, kojo serve runs the proxy itself)")
			}
			log := g.logger()
			// The standalone proxy has no database: what it refuses goes to
			// its log, one line per refusal, for the cluster's log pipeline.
			srv, err := app.NewProxy(boot, log, nil, func(d proxy.Decision) {
				if !d.Allowed {
					log.Warn("egress refused", "sandbox", d.SandboxID, "host", d.Host, "port", d.Port, "method", d.Method, "reason", d.Reason)
				}
			})
			if err != nil {
				return &exitError{ExitUsage, err}
			}
			defer func() { _ = srv.Close() }()
			log.Info("kojo-proxy is serving", "listen", boot.Sandbox.Proxy.Listen, "admin", boot.Sandbox.Proxy.AdminListen)
			if err := srv.Run(cmd.Context()); err != nil && cmd.Context().Err() == nil {
				return infra(err)
			}
			return nil
		},
	}
}

func migrateCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use: "migrate", GroupID: "run", Args: cobra.NoArgs,
		Short: "Apply pending database migrations and exit",
		RunE: func(cmd *cobra.Command, _ []string) error {
			boot, err := g.boot()
			if err != nil {
				return err
			}
			st, err := postgres.Open(cmd.Context(), postgres.Options{URL: boot.Database.URL, Logger: g.logger()})
			if err != nil {
				return infra(err)
			}
			defer st.Close()
			n, err := st.Migrate(cmd.Context())
			if err != nil {
				return infra(err)
			}
			g.printf("%d migration(s) applied\n", n)
			if !st.HasVector() {
				g.println("pgvector is not available: team memory uses full-text search only")
			}
			return nil
		},
	}
}

func doctorCmd(g *globals) *cobra.Command {
	var asJSON, skipProbe, remote bool
	cmd := &cobra.Command{
		Use: "doctor", GroupID: "setup", Args: cobra.NoArgs,
		Short: "Check that the deployment is safe and complete",
		Long: `Check the deployment described by kojo.yaml: database and migrations, the
sandbox driver and its isolation level, that egress is really blocked (a test
sandbox with an empty allowlist tries to get out), forge permissions, branch
protection on enabled repositories, chat tokens, the model gateway, budgets,
sign-in and the skill activation gate.

Exits 1 when a check fails. With --remote it asks a running server instead of
building the checks from the local config; the server then creates the test
sandbox, unless --skip-probe says not to.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var report *doctor.Report
			if remote {
				c, err := g.client()
				if err != nil {
					return err
				}
				raw, err := c.Doctor(cmd.Context(), skipProbe)
				if err != nil {
					return remoteErr(err)
				}
				report = &doctor.Report{}
				if err := json.Unmarshal(raw, report); err != nil {
					return infra(err)
				}
			} else {
				boot, err := g.boot()
				if err != nil {
					return err
				}
				// Doctor looks; it does not write the initial runtime config.
				a, err := app.Build(cmd.Context(), boot, app.Options{Logger: g.logger(), NoSeed: true})
				if err != nil {
					return infra(err)
				}
				defer a.Close()
				// The probe sandbox goes through the embedded proxy, so it has
				// to be listening while doctor runs.
				if a.Proxy != nil && !skipProbe {
					pctx, stop := context.WithCancel(cmd.Context())
					defer stop()
					perr := make(chan error, 1)
					go func() { perr <- a.Proxy.Run(pctx) }()
					select {
					case err := <-perr:
						g.eprintf("the embedded proxy could not start (%v).\nIf a kōjō server is running on this host, check it with: kojo doctor --remote\n\n", err)
					case <-time.After(300 * time.Millisecond):
					}
				}
				report = a.Doctor(cmd.Context(), skipProbe)
			}
			if asJSON {
				enc := json.NewEncoder(g.out)
				enc.SetIndent("", "  ")
				_ = enc.Encode(report)
			} else {
				printReport(g, report)
			}
			if !report.OK {
				return failed("doctor found problems")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the report as JSON")
	cmd.Flags().BoolVar(&skipProbe, "skip-probe", false, "skip the check that creates a test sandbox")
	cmd.Flags().BoolVar(&remote, "remote", false, "ask the running server (--server) instead of checking from the local config")
	return cmd
}

func printReport(g *globals, r *doctor.Report) {
	marks := map[string]string{doctor.OK: "ok  ", doctor.Warn: "warn", doctor.Fail: "FAIL", doctor.Skip: "skip"}
	counts := map[string]int{}
	w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
	for _, c := range r.Checks {
		counts[c.Status]++
		row(w, "%s\t%s\t%s\n", marks[c.Status], c.Name, c.Detail)
	}
	_ = w.Flush()
	g.printf("\n%d ok, %d warning(s), %d failed, %d skipped\n", counts[doctor.OK], counts[doctor.Warn], counts[doctor.Fail], counts[doctor.Skip])
}

func schemaCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use: "schema [name]", GroupID: "setup", Args: cobra.MaximumNArgs(1),
		Short: "Print a JSON Schema: kojo, skill, goals, kit, factory, schedules, config-export",
		Long: `Print the JSON Schema of one of kōjō's files, for editors and CI. Without a
name it lists them. The schemas are generated from the structs that load the
files, so they match what this binary accepts.`,
		RunE: func(_ *cobra.Command, args []string) error {
			all := schemas.All()
			if len(args) == 0 {
				names := make([]string, 0, len(all))
				for n := range all {
					names = append(names, n)
				}
				sort.Strings(names)
				g.println(strings.Join(names, "\n"))
				return nil
			}
			b, ok := all[args[0]]
			if !ok {
				return usage("there is no schema %q (run kojo schema to list them)", args[0])
			}
			_, _ = g.out.Write(b)
			return nil
		},
	}
}

func skillsCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "skills", GroupID: "use", Short: "List the skills in use, validate skill files, and ask for proposed changes"}
	var repo string
	list := &cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		Short: "List the skills a repository (or the org) resolves to, with the layer each comes from",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			list, problems, err := c.Skills(cmd.Context(), repo)
			if err != nil {
				return remoteErr(err)
			}
			w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
			rowln(w, "NAME\tLAYER\tTIER\tWRITES\tDESCRIPTION")
			for _, s := range list {
				layer := s.Layer
				if len(s.Overrides) > 0 {
					layer += " (overrides " + strings.Join(s.Overrides, ", ") + ")"
				}
				row(w, "%s\t%s\t%s\t%t\t%s\n", s.Name, layer, s.Tier, s.Writes, clipText(s.Description, 70))
			}
			_ = w.Flush()
			for k, p := range problems {
				g.eprintf("problem: %s: %s\n", k, p)
			}
			return nil
		},
	}
	list.Flags().StringVar(&repo, "repo", "", "repository as forge/owner/name (default: the org's skills)")
	validate := &cobra.Command{
		Use: "validate <dir>...", Args: cobra.MinimumNArgs(1),
		Short: "Validate skill directories, or a .factory/skills directory, without a server",
		Long: `Validate skills on disk: each argument is a skill directory (holding SKILL.md)
or a directory of skill directories such as .factory/skills. It parses
SKILL.md, goals.yaml and kit.yaml exactly as the server does. Use it in CI on
changes to .factory/.`,
		RunE: func(_ *cobra.Command, args []string) error {
			bad := 0
			for _, dir := range args {
				found, problems := loadSkillDir(dir)
				if len(found) == 0 && len(problems) == 0 {
					g.printf("FAIL  %s: no SKILL.md found\n", dir)
					bad++
				}
				names := make([]string, 0, len(found))
				for n := range found {
					names = append(names, n)
				}
				sort.Strings(names)
				for _, n := range names {
					g.printf("ok    %s (%d tool(s), %d check(s))\n", n, len(found[n].Tools), len(found[n].Goals.Checks))
				}
				for n, p := range problems {
					g.printf("FAIL  %s: %s\n", n, strings.ReplaceAll(p, "\n", "; "))
					bad++
				}
			}
			if bad > 0 {
				return failed("%d skill(s) do not validate", bad)
			}
			return nil
		},
	}
	cmd.AddCommand(list, validate, proposeCmd(g), proposalsCmd(g))
	return cmd
}

// proposalScope is the scope a --repo flag names: the repository's, or the
// org's when it is empty.
func proposalScope(repo string) string {
	if repo == "" {
		return store.ScopeOrg
	}
	return "repo:" + repo
}

func proposeCmd(g *globals) *cobra.Command {
	var repo string
	cmd := &cobra.Command{
		Use: "propose <skill>", Args: cobra.ExactArgs(1),
		Short: "Ask kōjō to propose a change to one of its skills now",
		Long: `Ask kōjō to propose a change to a skill's instructions or goals now, from the
evidence it has gathered: results the goal critic rejected, lessons learned
from reviews, pull requests closed unmerged or edited by a person.
Self-improvement must be on for the skill in settings/improvement of the
scope, and the evidence must reach its threshold. The proposal is written,
measured by evals against the version in use, and then waits for a person
to approve or reject it in the dashboard. Needs the operator role.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			scope := proposalScope(repo)
			p, err := c.StartProposal(cmd.Context(), scope, args[0])
			if err != nil {
				return remoteErr(err)
			}
			g.printf("%s  %s  %s/%s\n", p.ID, p.Status, p.Scope, p.Skill)
			g.eprintln("kōjō writes the proposal and measures it; a person approves or rejects it in the dashboard (kojo skills proposals lists it).")
			return nil
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "propose for the skill of this repository, as forge/owner/name (default: the org's)")
	return cmd
}

func proposalsCmd(g *globals) *cobra.Command {
	var repo, skill string
	var open, asJSON bool
	var limit int
	cmd := &cobra.Command{
		Use: "proposals", Args: cobra.NoArgs,
		Short: "List the changes kōjō proposed to its skills, newest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			scope := ""
			if repo != "" {
				scope = proposalScope(repo)
			}
			list, err := c.Proposals(cmd.Context(), scope, skill, open, limit)
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				return json.NewEncoder(g.out).Encode(list)
			}
			w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
			rowln(w, "ID\tSTATUS\tSCOPE\tSKILL\tPASS RATE\tLOOSENS\tAGE\tSUMMARY")
			for _, p := range list {
				rate := "-"
				if p.Measured && p.EvalRunID != "" {
					rate = fmt.Sprintf("%.0f%% (in use %.0f%%)", p.PassRate*100, p.BaselinePassRate*100)
				}
				row(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", p.ID, p.Status, p.Scope, p.Skill, rate, len(p.Loosens),
					time.Since(p.CreatedAt).Round(time.Minute), clipText(firstNonEmpty(p.Summary, p.Note), 60))
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "only the proposals for this repository's skills, as forge/owner/name")
	cmd.Flags().StringVar(&skill, "skill", "", "only this skill's proposals")
	cmd.Flags().BoolVar(&open, "open", false, "only those being written, measured or waiting for a person")
	cmd.Flags().IntVar(&limit, "limit", 30, "at most this many")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// loadSkillDir loads dir as one skill or as a directory of skills.
func loadSkillDir(dir string) (map[string]*skills.Skill, map[string]string) {
	if _, err := os.Stat(dir + "/" + skills.FileSkill); err == nil {
		// A single skill: load its parent, keep only it.
		parent, name := splitDir(dir)
		found, problems := skills.LoadDir(os.DirFS(parent), ".")
		one, oneProblems := map[string]*skills.Skill{}, map[string]string{}
		if s, ok := found[name]; ok {
			one[name] = s
		}
		if p, ok := problems[name]; ok {
			oneProblems[name] = p
		}
		return one, oneProblems
	}
	return skills.LoadDir(os.DirFS(dir), ".")
}

func splitDir(dir string) (parent, name string) {
	dir = strings.TrimRight(dir, "/")
	i := strings.LastIndexByte(dir, '/')
	if i < 0 {
		return ".", dir
	}
	return dir[:i], dir[i+1:]
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
