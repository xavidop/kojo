package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/xavidop/kojo/internal/client"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// limitKind is what `kojo limits set|unset <kind>` edits: a map of
// entries of settings/limits, or the budgets of settings/models (install).
type limitKind struct {
	object  string
	field   string // the key in the object: teams, repos, ..., budgets
	named   bool   // takes a name
	money   bool   // takes --per-day and --per-month
	running bool   // takes --max-running
}

var limitKinds = map[string]limitKind{
	"team":    {object: config.ObjLimits, field: "teams", named: true, money: true, running: true},
	"repo":    {object: config.ObjLimits, field: "repos", named: true, money: true, running: true},
	"skill":   {object: config.ObjLimits, field: "skills", named: true, money: true},
	"person":  {object: config.ObjLimits, field: "people", named: true, money: true, running: true},
	"trigger": {object: config.ObjLimits, field: "triggers", named: true, running: true},
	"install": {object: config.ObjModels, field: "budgets", money: true},
}

const limitKindList = "team, repo, skill, person, trigger or install"

// skillNoRunning is why a skill has no --max-running.
const skillNoRunning = "a skill has no --max-running: a session's skill is often unknown until the orchestrator delegates, so a claim cannot count it"

func limitsCmd(g *globals) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "limits", GroupID: "use", Args: cobra.NoArgs,
		Short: "Show every limit and what counts against it now; set and unset limits",
		Long: `Show the install's budgets and the limits of every team, repository, skill,
person and trigger, with what was spent over the last 24 hours and this
calendar month, the sessions running and queued, and the queued sessions each
limit holds back. People are listed for the operator role and up.

kojo limits set and kojo limits unset change them (settings/limits needs the
admin role; the install's budgets in settings/models need the operator role).`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			raw, err := c.Limits(cmd.Context())
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				g.println(strings.TrimSpace(string(raw)))
				return nil
			}
			var rep core.LimitsReport
			if err := json.Unmarshal(raw, &rep); err != nil {
				return infra(fmt.Errorf("read the limits: %w", err))
			}
			printLimits(g.out, &rep)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's JSON")
	cmd.AddCommand(limitsSetCmd(g), limitsUnsetCmd(g))
	return cmd
}

// money is a spend cell: what was spent, and the limit when there is one.
func money(spent, limit float64) string {
	if limit > 0 {
		return fmt.Sprintf("$%.2f of $%.2f", spent, limit)
	}
	return fmt.Sprintf("$%.2f", spent)
}

// running is a running-sessions cell: how many run, and the cap when there
// is one.
func running(n, limit int) string {
	if limit > 0 {
		return fmt.Sprintf("%d of %d", n, limit)
	}
	return fmt.Sprint(n)
}

func printLimits(out io.Writer, rep *core.LimitsReport) {
	in := rep.Install
	row(out, "install: %s in the last 24h, %s this month; %d running, %d queued, %d held (%d workers on this replica)",
		money(in.SpentDayUSD, in.PerDayUSD), money(in.SpentMonthUSD, in.PerMonthUSD), in.Running, in.Queued, in.Held, rep.Workers)
	if in.PerSessionUSD > 0 {
		row(out, "; at most $%.2f per session", in.PerSessionUSD)
	}
	rowln(out)

	section := func(title string, n int, header string, rows func(w io.Writer)) {
		rowln(out)
		if n == 0 {
			row(out, "%s: none\n", title)
			return
		}
		row(out, "%s:\n", title)
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		rowln(w, header)
		rows(w)
		_ = w.Flush()
	}
	usage := func(w io.Writer, name string, u core.LimitUsage, extra string) {
		row(w, "%s\t%s\t%s\t%s\t%d\t%d\t%s\n", name, money(u.SpentDayUSD, u.PerDayUSD), money(u.SpentMonthUSD, u.PerMonthUSD),
			running(u.Running, u.MaxRunning), u.Queued, u.Held, extra)
	}
	section("teams", len(rep.Teams), "TEAM\tDAY\tMONTH\tRUNNING\tQUEUED\tHELD\tREPOSITORIES", func(w io.Writer) {
		for _, t := range rep.Teams {
			usage(w, t.Name, t, strings.Join(t.Repos, ", "))
		}
	})
	section("repositories", len(rep.Repos), "REPOSITORY\tDAY\tMONTH\tRUNNING\tQUEUED\tHELD\tTEAM", func(w io.Writer) {
		for _, r := range rep.Repos {
			usage(w, r.Name, r, r.Team)
		}
	})
	section("skills", len(rep.Skills), "SKILL\tDAY\tMONTH\tHELD", func(w io.Writer) {
		for _, s := range rep.Skills {
			row(w, "%s\t%s\t%s\t%d\n", s.Name, money(s.SpentDayUSD, s.PerDayUSD), money(s.SpentMonthUSD, s.PerMonthUSD), s.Held)
		}
	})
	if rep.PeopleHidden {
		rowln(out)
		rowln(out, "people: hidden (needs the operator role)")
	} else {
		section("people", len(rep.People), "PERSON\tDAY\tMONTH\tRUNNING\tQUEUED\tHELD", func(w io.Writer) {
			for _, p := range rep.People {
				name := p.Name
				if p.Default {
					name += " (default)"
				}
				row(w, "%s\t%s\t%s\t%s\t%d\t%d\n", name, money(p.SpentDayUSD, p.PerDayUSD), money(p.SpentMonthUSD, p.PerMonthUSD),
					running(p.Running, p.MaxRunning), p.Queued, p.Held)
			}
		})
	}
	section("triggers", len(rep.Triggers), "TRIGGER\tRUNNING\tQUEUED\tHELD", func(w io.Writer) {
		for _, t := range rep.Triggers {
			row(w, "%s\t%s\t%d\t%d\n", t.Name, running(t.Running, t.MaxRunning), t.Queued, t.Held)
		}
	})
}

// limitTarget checks the kind and the name of a set or unset command. A
// person's name is trimmed and lower-cased: kōjō records people in lower
// case, and a key in any other form would never match.
func limitTarget(args []string) (limitKind, string, string, error) {
	kind, ok := limitKinds[args[0]]
	if !ok {
		return limitKind{}, "", "", usage("%q is not a kind of limit: use %s", args[0], limitKindList)
	}
	if !kind.named {
		if len(args) != 1 {
			return limitKind{}, "", "", usage("%s takes no name: kojo limits %s install [flags]", args[0], "set|unset")
		}
		return kind, args[0], "", nil
	}
	if len(args) != 2 {
		return limitKind{}, "", "", usage("%s needs a name: kojo limits set|unset %s <name> [flags]", args[0], args[0])
	}
	name := args[1]
	switch args[0] {
	case "person":
		name = strings.ToLower(strings.TrimSpace(name))
		if name != config.PeopleDefault {
			if err := config.ValidPersonKey(name); err != nil {
				return limitKind{}, "", "", usage("%v", err)
			}
		}
	case "repo":
		if !config.ValidLinkedRepo(name) {
			return limitKind{}, "", "", usage("repos: %q is not forge/owner/name", name)
		}
	}
	return kind, args[0], name, nil
}

func limitsSetCmd(g *globals) *cobra.Command {
	var perDay, perMonth float64
	var maxRunning int
	cmd := &cobra.Command{
		Use:   "set <team|repo|skill|person|trigger|install> [name] [--per-day USD] [--per-month USD] [--max-running N]",
		Args:  cobra.RangeArgs(1, 2),
		Short: "Set a limit: of a team, repository, skill, person or trigger (settings/limits), or the install's budgets (settings/models)",
		Long: `Set the limits of one entry. Only the flags given change; the entry's other
limits stay. A person's key is an email or <surface>:<id> (github:alice,
token:ci-nightly), or default for everyone without an entry of their own; an
entry of a person replaces the default as a whole, so a person set with no
flag at all is exempt from people.default.

The command reads the object, changes the entry, and writes it back with the
revision it read: if someone changed the object in between, nothing is
written and the command says to run it again.`,
		Example: `  kojo limits set team platform --per-day 50 --max-running 3
  kojo limits set repo github/acme/api --per-month 300
  kojo limits set skill fix-bug --per-day 20 --per-month 300
  kojo limits set person default --per-day 10 --max-running 2
  kojo limits set person alice@example.com
  kojo limits set trigger eval --max-running 2
  kojo limits set install --per-month 3000`,
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, kindName, name, err := limitTarget(args)
			if err != nil {
				return err
			}
			f := cmd.Flags()
			day, month, run := f.Changed("per-day"), f.Changed("per-month"), f.Changed("max-running")
			switch {
			case run && kindName == "skill":
				return usage("%s", skillNoRunning)
			case run && !kind.running:
				return usage("%s has no --max-running", kindName)
			case (day || month) && !kind.money:
				return usage("%s takes only --max-running", kindName)
			case !day && !month && !run && kindName != "person":
				return usage("give --per-day, --per-month or --max-running")
			case perDay < 0 || perMonth < 0:
				return usage("limits cannot be negative")
			case run && (maxRunning < 0 || maxRunning > config.MaxRunningLimit):
				return usage("--max-running is 0 to %d", config.MaxRunningLimit)
			}
			c, err := g.client()
			if err != nil {
				return err
			}
			emptied := false
			rev, changed, err := editObject(cmd.Context(), c, kind.object, commandLine(cmd, args), func(content map[string]any) error {
				if !kind.named {
					budgets := childMap(content, kind.field)
					if day {
						budgets["per_day_usd"] = perDay
					}
					if month {
						budgets["per_month_usd"] = perMonth
					}
					content[kind.field] = budgets
					return nil
				}
				entries := childMap(content, kind.field)
				entry := childMap(entries, name)
				if kindName == "trigger" {
					entry = map[string]any{"max_running": maxRunning}
				} else {
					// 0 is no limit: the field is left out, not written.
					setOrDrop(entry, "per_day_usd", day, perDay)
					setOrDrop(entry, "per_month_usd", month, perMonth)
					setOrDrop(entry, "max_running", run, float64(maxRunning))
				}
				if err := checkEntry(kindName, name, entry); err != nil {
					return err
				}
				entries[name] = entry
				content[kind.field] = entries
				emptied = kindName == "person" && name != config.PeopleDefault && noLimit(entry)
				return nil
			})
			if err != nil {
				return err
			}
			reportWrite(g, kind.object, rev, changed)
			if emptied {
				g.printf("%s has an entry with no limit: people.default no longer applies to them. Remove the entry with kojo limits unset person %s.\n", name, name)
			}
			return nil
		},
	}
	cmd.Flags().Float64Var(&perDay, "per-day", 0, "USD over the last 24 hours (0 for no limit)")
	cmd.Flags().Float64Var(&perMonth, "per-month", 0, "USD since the first of the calendar month, UTC (0 for no limit)")
	cmd.Flags().IntVar(&maxRunning, "max-running", 0, "sessions running at once (0 for no cap)")
	return cmd
}

func limitsUnsetCmd(g *globals) *cobra.Command {
	var day, month, run bool
	cmd := &cobra.Command{
		Use:   "unset <team|repo|skill|person|trigger|install> [name] [--per-day] [--per-month] [--max-running]",
		Args:  cobra.RangeArgs(1, 2),
		Short: "Remove limits: the ones named by flags, or the whole entry when no flag is given",
		Long: `Remove the limits the flags name, or the whole entry when no flag is given. A
team, repository or skill entry left with no limit is removed; a trigger is
always removed whole. A person's entry left with no limit stays: it exempts
that person from people.default, and the command says so. kojo limits unset
install removes the daily and monthly budgets, never per_session_usd.`,
		Example: `  kojo limits unset skill fix-bug --per-day
  kojo limits unset person alice@example.com
  kojo limits unset install --per-month`,
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, kindName, name, err := limitTarget(args)
			if err != nil {
				return err
			}
			switch {
			case run && !kind.running:
				return usage("%s has no --max-running", kindName)
			case (day || month) && !kind.money:
				return usage("%s has only --max-running", kindName)
			}
			fields := []string{}
			if day {
				fields = append(fields, "per_day_usd")
			}
			if month {
				fields = append(fields, "per_month_usd")
			}
			if run {
				fields = append(fields, "max_running")
			}
			c, err := g.client()
			if err != nil {
				return err
			}
			emptied, missing := false, false
			rev, changed, err := editObject(cmd.Context(), c, kind.object, commandLine(cmd, args), func(content map[string]any) error {
				if !kind.named {
					budgets := childMap(content, kind.field)
					if len(fields) == 0 {
						fields = []string{"per_day_usd", "per_month_usd"}
					}
					for _, f := range fields {
						delete(budgets, f)
					}
					content[kind.field] = budgets
					return nil
				}
				entries := childMap(content, kind.field)
				raw, ok := entries[name]
				if !ok {
					missing = true
					return nil
				}
				entry, _ := raw.(map[string]any)
				if len(fields) == 0 || kindName == "trigger" {
					entry = nil
				}
				for _, f := range fields {
					delete(entry, f)
				}
				switch {
				case noLimit(entry) && kindName == "person" && name != config.PeopleDefault && len(fields) > 0:
					entries[name] = map[string]any{}
					emptied = true
				case noLimit(entry):
					delete(entries, name)
				default:
					entries[name] = entry
				}
				if len(entries) == 0 {
					delete(content, kind.field)
				} else {
					content[kind.field] = entries
				}
				return nil
			})
			if err != nil {
				return err
			}
			if missing {
				g.printf("%s %s has no limits: nothing changed\n", kindName, name)
				return nil
			}
			reportWrite(g, kind.object, rev, changed)
			if emptied {
				g.printf("%s has an entry with no limit: people.default no longer applies to them. Remove the entry with kojo limits unset person %s.\n", name, name)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&day, "per-day", false, "remove the daily limit")
	cmd.Flags().BoolVar(&month, "per-month", false, "remove the monthly limit")
	cmd.Flags().BoolVar(&run, "max-running", false, "remove the cap on running sessions")
	return cmd
}

// setOrDrop sets a limit given on the command line, or removes it when it
// is 0 (no limit).
func setOrDrop(entry map[string]any, key string, given bool, v float64) {
	switch {
	case !given:
	case v == 0:
		delete(entry, key)
	default:
		entry[key] = v
	}
}

// noLimit reports whether an entry limits nothing: no field, or only
// zeros. A person's such entry exempts them from people.default.
func noLimit(entry map[string]any) bool {
	b, _ := json.Marshal(entry)
	var l config.Limit
	return json.Unmarshal(b, &l) == nil && l.Empty()
}

// checkEntry validates one edited entry with the server's own rules, so a
// mistake is a usage error before anything is written.
func checkEntry(kind, name string, entry map[string]any) error {
	b, _ := json.Marshal(entry)
	var lim config.Limits
	switch kind {
	case "trigger":
		var t config.TriggerLimit
		_ = json.Unmarshal(b, &t)
		lim.Triggers = map[string]config.TriggerLimit{name: t}
	default:
		var l config.Limit
		if err := json.Unmarshal(b, &l); err != nil {
			return usage("%s %s: %v", kind, name, err)
		}
		switch kind {
		case "team":
			lim.Teams = map[string]config.Limit{name: l}
		case "repo":
			lim.Repos = map[string]config.Limit{name: l}
		case "skill":
			lim.Skills = map[string]config.Limit{name: l}
		case "person":
			lim.People = map[string]config.Limit{name: l}
		}
	}
	if err := lim.Validate(); err != nil {
		return usage("%v", err)
	}
	return nil
}

// childMap returns m[key] as a map, a new one when it is missing or not a
// map.
func childMap(m map[string]any, key string) map[string]any {
	if c, ok := m[key].(map[string]any); ok {
		return c
	}
	return map[string]any{}
}

// commandLine is the command as typed, for the revision's message.
func commandLine(cmd *cobra.Command, args []string) string {
	parts := append([]string{cmd.CommandPath()}, args...)
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if f.Value.Type() == "bool" {
			parts = append(parts, "--"+f.Name)
			return
		}
		parts = append(parts, "--"+f.Name, f.Value.String())
	})
	return strings.Join(parts, " ")
}

// editObject reads the org's object, lets edit change it as generic JSON
// (so fields this CLI does not know are kept), and writes it back with the
// revision it read. A 404 is an empty object with no revision to check.
func editObject(ctx context.Context, c *client.Client, object, message string, edit func(content map[string]any) error) (*store.Revision, bool, error) {
	content, base := map[string]any{}, ""
	rev, err := c.ConfigObject(ctx, store.ScopeOrg, object)
	switch {
	case client.IsNotFound(err):
	case err != nil:
		return nil, false, remoteErr(err)
	default:
		base = rev.ID
		if len(rev.Content) > 0 {
			if err := json.Unmarshal(rev.Content, &content); err != nil || content == nil {
				return nil, false, infra(fmt.Errorf("read %s: %v", object, err))
			}
		}
	}
	if err := edit(content); err != nil {
		return nil, false, err
	}
	raw, err := json.Marshal(content)
	if err != nil {
		return nil, false, infra(err)
	}
	out, changed, err := c.PutConfigObject(ctx, store.ScopeOrg, object, raw, base, message)
	switch {
	case client.IsConflict(err):
		return nil, false, failed("%s changed since it was read: run the command again", object)
	case err != nil:
		return nil, false, remoteErr(err)
	}
	return out, changed, nil
}

func reportWrite(g *globals, object string, rev *store.Revision, changed bool) {
	if !changed {
		g.printf("%s is unchanged\n", object)
		return
	}
	g.printf("%s is now at revision %s\n", object, rev.ID)
}
