package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/client"
	"github.com/xavidop/kojo/internal/store"
)

// historyFlags are the flags of kojo eval --history.
type historyFlags struct {
	repo, testCmd, since string
	engine               string
	limit                int
	validateOnly, yes    bool
}

func (h *historyFlags) register(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&h.repo, "history", "", "evaluate on issues this repository fixed (forge/owner/name): merged pull requests replayed at the commit before the fix")
	f.StringVar(&h.testCmd, "test-cmd", "", "with --history: the shell command that runs the repository's tests; the fix's test files are in KOJO_HIDDEN_TESTS, one per line")
	f.IntVar(&h.limit, "limit", 0, "with --history: the most cases to take, 1 to 50 (required)")
	f.StringVar(&h.since, "since", "", "with --history: only pull requests merged since this date (2026-06-01) or this many days (30d); default 90 days")
	f.BoolVar(&h.validateOnly, "validate-only", false, "with --history: mine and check the cases, report the cost bound, and run no model")
	f.BoolVarP(&h.yes, "yes", "y", false, "with --history: run the valid cases without asking")
}

// historySince turns --since into what the API takes.
func historySince(s string, now time.Time) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return "", usage("--since %q is neither a date (2026-06-01) nor a number of days (30d)", s)
		}
		return now.UTC().AddDate(0, 0, -n).Format(time.DateOnly), nil
	}
	if _, err := time.Parse(time.DateOnly, s); err != nil {
		return "", usage("--since %q is neither a date (2026-06-01) nor a number of days (30d)", s)
	}
	return s, nil
}

// historyEval runs kojo eval --history against the server: mine and
// validate, report, ask, run, report.
func historyEval(cmd *cobra.Command, g *globals, skill string, h historyFlags, minRate float64) error {
	switch {
	case strings.TrimSpace(h.testCmd) == "":
		return usage("--history needs --test-cmd: the command whose result judges each case")
	case h.limit <= 0 || h.limit > 50:
		return usage("--history needs --limit, 1 to 50: every case runs live models")
	}
	since, err := historySince(h.since, time.Now())
	if err != nil {
		return err
	}
	c, err := g.client()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	id, err := c.StartHistoryEval(ctx, client.HistoryEval{Skill: skill, Repo: h.repo, TestCmd: h.testCmd, Limit: h.limit, Since: since, Engine: h.engine})
	if err != nil {
		return remoteErr(err)
	}
	g.eprintf("eval %s: mining %s and checking each case in a sandbox; no model runs yet\n", id, h.repo)
	run, err := waitEval(ctx, c, id, store.EvalValidating)
	if err != nil {
		return remoteErr(err)
	}
	printHistoryEval(g, run)
	if run.Status == store.EvalFailed {
		return failed("eval %s: %s", id, run.History.Error)
	}
	est := run.History.Estimate
	switch {
	case est == nil || est.Cases == 0:
		return failed("eval %s: no valid case to run", id)
	case est.Problem != "":
		return usage("eval %s cannot run: %s", id, est.Problem)
	case h.validateOnly:
		g.printf("\nValidated. To run the %d case(s), confirm eval %s in the dashboard, or run this again without --validate-only.\n", est.Cases, id)
		return nil
	}
	if !h.yes {
		ok, err := confirmPrompt(cmd.InOrStdin(), g, fmt.Sprintf("\nRun %d case(s) on live models, at most $%.2f? [y/N] ", est.Cases, est.MaxCostUSD))
		if err != nil {
			return err
		}
		if !ok {
			g.printf("Not confirmed: no model ran. Eval %s stays validated; it can be confirmed later in the dashboard.\n", id)
			return nil
		}
	}
	if _, err := c.ConfirmHistoryEval(ctx, id, est.MaxCostUSD); err != nil {
		return remoteErr(err)
	}
	g.eprintf("eval %s: running %d case(s)\n", id, est.Cases)
	if run, err = waitEval(ctx, c, id, store.EvalRunning); err != nil {
		return remoteErr(err)
	}
	g.println()
	printHistoryEval(g, run)
	switch {
	case run.Status != store.EvalDone:
		return failed("eval %s did not finish: %s", id, run.Status)
	case minRate >= 0 && run.PassRate < minRate:
		return failed("eval %s: %.0f%% passed, below the required %.0f%%", id, run.PassRate*100, minRate*100)
	}
	return nil
}

// confirmPrompt asks a yes/no question on the terminal. Without an answer
// (no terminal, end of input) it is a usage error: --yes is how a script
// confirms.
func confirmPrompt(in io.Reader, g *globals, question string) (bool, error) {
	g.eprintf("%s", question)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return false, usage("no answer to confirm the run: pass --yes to run without asking")
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

// waitEval polls an eval run while it is in the given status.
func waitEval(ctx context.Context, c *client.Client, id, while string) (*store.EvalRun, error) {
	for {
		r, err := c.Eval(ctx, id)
		if err != nil {
			return nil, err
		}
		if r.Status != while {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// printHistoryEval prints a history eval: the mining summary, the cases,
// and either the cost bound or the pass rate.
func printHistoryEval(g *globals, r *store.EvalRun) {
	h := r.History
	if h == nil {
		printEval(g, r)
		return
	}
	g.printf("%s on the history of %s: %d merged pull request(s) looked at, %d case(s), %d skipped\n",
		r.Skill, h.Repo, h.Scanned, len(r.Cases), len(h.Skipped))
	w := tabwriter.NewWriter(g.out, 2, 4, 2, ' ', 0)
	for _, s := range h.Skipped {
		row(w, "  skipped\t#%d\t%s\n", s.PR, s.Reason)
	}
	for _, c := range r.Cases {
		hc := c.History
		if hc == nil {
			continue
		}
		cost, sim := "-", "-"
		if c.SessionID != "" {
			cost = fmt.Sprintf("$%.2f", c.CostUSD)
		}
		if c.Similarity >= 0 {
			sim = fmt.Sprintf("%.0f%%", c.Similarity*100)
		}
		critic := "-"
		if hc.CriticPassed != nil {
			critic = map[bool]string{true: "accepted", false: "rejected"}[*hc.CriticPassed]
		}
		row(w, "  %s\tissue #%d\tfix #%d\tcritic %s\tsimilarity %s\t%s\t%s\n", strings.ToUpper(hc.State), hc.Issue, hc.PR, critic, sim, cost, clipText(hc.Reason, 100))
	}
	_ = w.Flush()
	switch r.Status {
	case store.EvalValidated:
		if e := h.Estimate; e != nil {
			g.printf("%d valid case(s); at most $%.2f ($%.2f per-session budget each)", e.Cases, e.MaxCostUSD, e.PerSessionUSD)
			if e.DailyCapUSD > 0 {
				g.printf("; $%.2f of the $%.2f daily budget spent in the last 24h", e.SpentTodayUSD, e.DailyCapUSD)
			}
			g.println()
		}
	case store.EvalDone:
		g.printf("%.0f%% passed the fix's tests; cost $%.2f\n", r.PassRate*100, r.CostUSD)
	}
}
