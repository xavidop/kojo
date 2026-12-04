package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/client"
	"github.com/xavidop/kojo/internal/store"
)

func campaignsCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "campaigns", GroupID: "use", Short: "Run one task across many repositories: create, list, show, continue, cancel and retry campaigns"}
	cmd.AddCommand(campaignCreateCmd(g), campaignListCmd(g), campaignShowCmd(g), campaignContinueCmd(g),
		campaignOpCmd(g, "cancel", "Cancel a campaign and ask its open sessions to stop"),
		campaignOpCmd(g, "retry", "Run a campaign's failed repositories again"))
	return cmd
}

func campaignCreateCmd(g *globals) *cobra.Command {
	var in client.NewCampaign
	var inputs []string
	var maxParallel, pilot int
	var yes, asJSON bool
	cmd := &cobra.Command{
		Use: "create", Args: cobra.NoArgs, Short: "Create a campaign, show what it can cost, and start it once confirmed",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(in.Task) == "" && strings.TrimSpace(in.Skill) == "" {
				return usage("give --task, the text every session gets, or --skill")
			}
			if len(in.Repos) == 0 && in.Team == "" && in.Match == "" {
				return usage("choose the repositories with --repo, --team or --match")
			}
			var err error
			if in.Inputs, err = runInputs(inputs, nil); err != nil {
				return err
			}
			if len(in.Inputs) == 0 {
				in.Inputs = nil
			}
			if cmd.Flags().Changed("max-parallel") {
				in.MaxParallel = &maxParallel
			}
			if cmd.Flags().Changed("pilot") {
				in.Pilot = &pilot
			}
			c, err := g.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			camp, err := c.CreateCampaign(ctx, in)
			if err != nil {
				return remoteErr(err)
			}
			if !asJSON {
				printCampaignPlan(g, camp)
			}
			if camp.Estimate.Problem != "" {
				if asJSON {
					_ = printJSON(g, camp)
				}
				return usage("campaign %s stays pending: %s", camp.ID, camp.Estimate.Problem)
			}
			if !yes {
				question := fmt.Sprintf("\nStart %d session(s), at most $%.2f? [y/N] ", len(camp.Repos), camp.Estimate.MaxCostUSD)
				ok, err := confirmPrompt(cmd.InOrStdin(), g, question)
				if err != nil {
					return err
				}
				if !ok {
					if asJSON {
						return printJSON(g, camp)
					}
					g.printf("Not confirmed: nothing runs. Campaign %s stays pending; it can be confirmed later in the dashboard.\n", camp.ID)
					return nil
				}
			}
			if camp, err = c.ConfirmCampaign(ctx, camp.ID, camp.Estimate.MaxCostUSD); err != nil {
				return remoteErr(err)
			}
			if asJSON {
				return printJSON(g, camp)
			}
			g.printf("Campaign %s is %s.", camp.ID, campaignStatus(&store.CampaignView{Campaign: *camp}))
			if camp.Pilot > 0 && camp.Pilot < len(camp.Repos) {
				g.printf(" The first %d repositories run first; it then pauses until someone continues it.", camp.Pilot)
			}
			g.printf("\nFollow it with: kojo campaigns show %s\n", camp.ID)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&in.Title, "title", "", "a name for the campaign, one line of at most 200 characters (default: the task's first line, or the skill)")
	f.StringVar(&in.Task, "task", "", "what every session is asked to do (required unless --skill is given)")
	f.StringVar(&in.Skill, "skill", "", "run this skill directly in every repository (default: the orchestrator chooses)")
	f.StringArrayVar(&in.Repos, "repo", nil, "a repository as forge/owner/name (repeatable)")
	f.StringVar(&in.Team, "team", "", "every repository the team owns (rbac teams)")
	f.StringVar(&in.Match, "match", "", "every enabled repository matching this pattern, such as github/acme/svc-*")
	f.IntVar(&maxParallel, "max-parallel", 0, "at most this many open sessions, 1 to 50 (default 5)")
	f.IntVar(&pilot, "pilot", 0, "run this many repositories first, then pause (default 3; 0 for no pilot)")
	f.StringArrayVar(&inputs, "input", nil, "a named value for the skills, as name=value (repeatable)")
	f.BoolVarP(&yes, "yes", "y", false, "start without asking")
	f.BoolVar(&asJSON, "json", false, "print the campaign as JSON")
	return cmd
}

// printCampaignPlan prints what a new campaign will run and what it can
// cost.
func printCampaignPlan(g *globals, c *store.Campaign) {
	g.printf("Campaign %s: %s\n\n%d repositories:\n", c.ID, c.Title, len(c.Repos))
	for _, r := range c.Repos {
		g.printf("  %s\n", r)
	}
	if len(c.Skipped) > 0 {
		g.printf("\n%d skipped:\n", len(c.Skipped))
		w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
		for _, s := range c.Skipped {
			row(w, "  %s\t%s\n", s.Repo, s.Reason)
		}
		_ = w.Flush()
	}
	pilot := "no pilot"
	if c.Pilot > 0 && c.Pilot < len(c.Repos) {
		pilot = fmt.Sprintf("a pilot of %d", c.Pilot)
	}
	g.printf("\nAt most %d at a time, %s.\n", c.MaxParallel, pilot)
	if e := c.Estimate; e.Problem == "" {
		g.printf("At most $%.2f: $%.2f a session (the per-session budget) for %d repositories.\n", e.MaxCostUSD, e.PerSessionUSD, len(c.Repos))
	}
}

func campaignListCmd(g *globals) *cobra.Command {
	var status string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use: "list", Args: cobra.NoArgs, Short: "List campaigns, newest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			list, err := c.Campaigns(cmd.Context(), status, limit)
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				return json.NewEncoder(g.out).Encode(list)
			}
			w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
			// A listing has no rows, so no pull request counts: show has them.
			rowln(w, "ID\tSTATUS\tREPOS\tOVER\tSPENT\tBOUND\tAGE\tTITLE")
			for i := range list {
				v := &list[i]
				row(w, "%s\t%s\t%d\t%d\t$%.2f\t%s\t%s\t%s\n", v.ID, campaignStatus(v), v.Totals.Repos, v.Totals.Over,
					v.Totals.SpentUSD, campaignBound(&v.Campaign),
					time.Since(v.CreatedAt).Round(time.Minute), clipText(v.Title, 50))
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&status, "status", "", "pending, running, paused, done or cancelled")
	cmd.Flags().IntVar(&limit, "limit", 30, "at most this many")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func campaignShowCmd(g *globals) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "show <campaign>", Args: cobra.ExactArgs(1), Short: "Show a campaign and where each repository stands",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			v, err := c.Campaign(cmd.Context(), args[0])
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				return printJSON(g, v)
			}
			g.printf("%s  %s  %s\n", v.ID, campaignStatus(v), v.Title)
			if v.Status == store.CampaignPaused && v.Problem != "" {
				g.printf("%s. Continue it once settings/models bounds what a session costs.\n", v.Problem)
			}
			g.printf("%d repositories, %d over; %d pull request(s) open, %d merged; spent $%.2f of %s\n\n",
				v.Totals.Repos, v.Totals.Over, v.Totals.Open, v.Totals.Merged, v.Totals.SpentUSD, campaignBound(&v.Campaign))
			w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
			rowln(w, "REPO\tSTATUS\tSESSION\tCOST\tPULL REQUEST\tPR STATE")
			for _, r := range v.Rows {
				pr := ""
				if r.PR != nil {
					pr = r.PR.URL
				}
				status := r.Status
				if r.Error != "" {
					status += ": " + clipText(r.Error, 60)
				}
				row(w, "%s\t%s\t%s\t$%.2f\t%s\t%s\n", r.Repo, status, r.SessionID, r.CostUSD, pr, r.PRState)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			if len(v.Skipped) > 0 {
				g.printf("\nSkipped:\n")
				for _, s := range v.Skipped {
					g.printf("  %s: %s\n", s.Repo, s.Reason)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func campaignContinueCmd(g *globals) *cobra.Command {
	var maxCost float64
	cmd := &cobra.Command{
		Use: "continue <campaign>", Args: cobra.ExactArgs(1), Short: "Start a paused campaign again: after its pilot, or with a higher bound",
		RunE: func(cmd *cobra.Command, args []string) error {
			if maxCost < 0 {
				return usage("--max-cost-usd cannot be negative")
			}
			c, err := g.client()
			if err != nil {
				return err
			}
			camp, err := c.ContinueCampaign(cmd.Context(), args[0], maxCost)
			if err != nil {
				return remoteErr(err)
			}
			g.printf("Campaign %s is %s; bound %s.\n", camp.ID, campaignStatus(&store.CampaignView{Campaign: *camp}), campaignBound(camp))
			return nil
		},
	}
	cmd.Flags().Float64Var(&maxCost, "max-cost-usd", 0, "raise the bound to this many dollars (needed to continue after a cost pause)")
	return cmd
}

// campaignOpCmd is cancel or retry: a POST with no body.
func campaignOpCmd(g *globals, op, short string) *cobra.Command {
	return &cobra.Command{
		Use: op + " <campaign>", Args: cobra.ExactArgs(1), Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			call := c.CancelCampaign
			if op == "retry" {
				call = c.RetryCampaign
			}
			camp, err := call(cmd.Context(), args[0])
			if err != nil {
				return remoteErr(err)
			}
			g.printf("Campaign %s is %s.\n", camp.ID, campaignStatus(&store.CampaignView{Campaign: *camp}))
			return nil
		},
	}
}

// campaignStatus is the status, with why a paused campaign is paused.
func campaignStatus(v *store.CampaignView) string {
	switch {
	case v.Status == store.CampaignPaused && v.Paused == store.PausedPilot:
		return "paused after its pilot"
	case v.Status == store.CampaignPaused && v.Paused == store.PausedCost:
		return "paused at its cost bound"
	case v.Status == store.CampaignPaused && v.Paused == store.PausedBound:
		return "paused: its cost is not bounded"
	}
	return v.Status
}

// campaignBound is the confirmed bound, or the estimate while pending.
func campaignBound(c *store.Campaign) string {
	switch {
	case c.MaxCostUSD > 0:
		return fmt.Sprintf("$%.2f", c.MaxCostUSD)
	case c.Estimate.Problem != "":
		return "unbounded"
	}
	return fmt.Sprintf("$%.2f (estimate)", c.Estimate.MaxCostUSD)
}

func printJSON(g *globals, v any) error {
	enc := json.NewEncoder(g.out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
