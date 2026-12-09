package cli

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/store"
)

func knowledgeCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "knowledge", GroupID: "use", Args: cobra.NoArgs,
		Short: "Read what sessions flagged as wrong or missing in team knowledge, and the curator's proposals",
		// Runnable, so that a word that is no subcommand (approve and reject
		// are the dashboard's) is a usage error and not a help page.
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	cmd.AddCommand(knowledgeFlagsCmd(g), knowledgeProposalsCmd(g), knowledgeCurateCmd(g))
	return cmd
}

// cell is text from the server (a flag's words, a person's name, a
// topic) as one short, safe piece of a table line.
func cell(s string, n int) string { return oneLine(plain(s), n) }

func knowledgeFlagsCmd(g *globals) *cobra.Command {
	var scope, repo, skill, status, about string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use: "flags", Args: cobra.NoArgs, Short: "List flags raised by sessions about knowledge that is wrong or missing, newest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			q := url.Values{"scope": {scope}, "repo": {repo}, "skill": {skill}, "status": {status}, "about": {about}}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			raw, err := c.KnowledgeFlags(cmd.Context(), q)
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				g.println(strings.TrimRight(string(raw), "\n"))
				return nil
			}
			var body struct {
				Flags []store.Flag `json:"flags"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				return infra(err)
			}
			if len(body.Flags) == 0 {
				g.println("No flags.")
				return nil
			}
			w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
			row(w, "TIME\tSTATUS\tABOUT\tKIND\tREPOSITORY\tSKILL\tSUBJECT\tWHAT\n")
			for _, f := range body.Flags {
				row(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", f.CreatedAt.Local().Format("2006-01-02 15:04"), cell(f.Status, 20),
					cell(f.About, 20), cell(f.Kind, 20), dash(cell(f.Repo, 60)), dash(cell(f.Skill, 40)), dash(cell(f.Subject, 40)), cell(f.What, 80))
			}
			return w.Flush()
		},
	}
	f := cmd.Flags()
	f.StringVar(&scope, "scope", "", "whose flags: org or repo:<forge/owner/name>")
	f.StringVar(&repo, "repo", "", "only flags raised in a session of this repository")
	f.StringVar(&skill, "skill", "", "only flags raised by this skill")
	f.StringVar(&status, "status", "", "open, used, dismissed or expired")
	f.StringVar(&about, "about", "", "what the flag is about, such as memory or skill")
	f.IntVar(&limit, "limit", 0, "at most this many flags (default 100, at most 500)")
	f.BoolVar(&asJSON, "json", false, "print the server's answer as JSON")
	return cmd
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func knowledgeProposalsCmd(g *globals) *cobra.Command {
	var scope string
	var open, asJSON bool
	cmd := &cobra.Command{
		Use: "proposals [<id>]", Args: cobra.MaximumNArgs(1),
		Short: "List the curator's proposals to change team memory, or show one with its operations and pull request",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			if len(args) == 1 {
				raw, err := c.KnowledgeProposal(cmd.Context(), args[0])
				if err != nil {
					return remoteErr(err)
				}
				if asJSON {
					g.println(strings.TrimRight(string(raw), "\n"))
					return nil
				}
				var body struct {
					Proposal store.Curation `json:"proposal"`
				}
				if err := json.Unmarshal(raw, &body); err != nil {
					return infra(err)
				}
				printProposal(g, &body.Proposal)
				return nil
			}
			q := url.Values{"scope": {scope}}
			if open {
				q.Set("open", "true")
			}
			raw, err := c.KnowledgeProposals(cmd.Context(), q)
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				g.println(strings.TrimRight(string(raw), "\n"))
				return nil
			}
			var body struct {
				Proposals []store.Curation `json:"proposals"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				return infra(err)
			}
			if len(body.Proposals) == 0 {
				g.println("No proposals.")
				return nil
			}
			w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
			row(w, "ID\tTIME\tSTATUS\tSCOPE\tOPERATIONS\tSUMMARY\n")
			for _, p := range body.Proposals {
				row(w, "%s\t%s\t%s\t%s\t%d\t%s\n", cell(p.ID, 40), p.CreatedAt.Local().Format("2006-01-02 15:04"), cell(p.Status, 20),
					cell(p.Scope, 60), len(p.Operations), cell(p.Summary, 80))
			}
			return w.Flush()
		},
	}
	f := cmd.Flags()
	f.StringVar(&scope, "scope", "", "whose proposals: org or repo:<forge/owner/name>")
	f.BoolVar(&open, "open", false, "only proposals that are not final")
	f.BoolVar(&asJSON, "json", false, "print the server's answer as JSON")
	return cmd
}

// printProposal prints one proposal: where it stands, who is approving
// it and its pull request, then each operation with its decision.
func printProposal(g *globals, p *store.Curation) {
	g.printf("Proposal %s: %s, scope %s\n", cell(p.ID, 40), cell(p.Status, 20), cell(p.Scope, 60))
	if p.Summary != "" {
		g.printf("%s\n", cell(p.Summary, 300))
	}
	if p.Note != "" {
		g.printf("Note: %s\n", cell(p.Note, 300))
	}
	if p.Approving != nil {
		g.printf("It is being approved by %s since %s.\n", cell(p.Approving.By, 80), p.Approving.At.Local().Format(time.DateTime))
	}
	if pr := p.PullRequest; pr != nil {
		switch pr.Number {
		case 0:
			// An approval that did not finish: the branch exists, the
			// pull request is not open.
			g.printf("Pull request not opened yet")
		default:
			g.printf("Pull request #%d", pr.Number)
			if pr.URL != "" {
				g.printf(": %s", cell(pr.URL, 200))
			}
		}
		if pr.Branch != "" {
			g.printf(" (branch %s)", cell(pr.Branch, 200))
		}
		g.printf("\n")
	}
	if p.DecidedBy != "" {
		g.printf("Decided by %s", cell(p.DecidedBy, 80))
		if p.Reason != "" {
			g.printf(": %s", cell(p.Reason, 200))
		}
		g.printf("\n")
	}
	if len(p.Operations) == 0 {
		g.println("No operations.")
		return
	}
	for i, op := range p.Operations {
		printOperation(g, i+1, op)
	}
}

// printOperation prints one operation: what it is and touches, then its
// text whole. Text from the server is cleaned and indented under the
// operation, so none of it starts a line that looks like kōjō's own.
func printOperation(g *globals, n int, op store.CurationOp) {
	g.printf("\n%d. %s", n, cell(op.Op, 20))
	if op.ID != "" {
		g.printf(" (%s)", cell(op.ID, 40))
	}
	g.printf(", decision: %s\n", dash(cell(op.Decision, 20)))
	field := func(label, v string) {
		if v = cell(v, 300); v != "" {
			g.printf("      %s: %s\n", label, v)
		}
	}
	if len(op.IDs) > 0 {
		ids := make([]string, len(op.IDs))
		for i, id := range op.IDs {
			ids[i] = cell(id, 40)
		}
		field("Memories", strings.Join(ids, ", "))
	}
	field("Flag", op.Flag)
	field("File", op.Path)
	field("Skill", op.Skill)
	field("Server", op.Server)
	field("Kind", op.Kind)
	field("Topic", op.Topic)
	field("Curator's topic", op.OriginalTopic)
	field("Link", op.URL)
	field("Reason", op.Reason)
	field("Edited by", op.EditedBy)
	field("Note", op.Note)
	list := func(label string, items []string) {
		cleaned := make([]string, 0, len(items))
		for _, it := range items {
			if it = cell(it, 40); it != "" {
				cleaned = append(cleaned, it)
			}
		}
		field(label, strings.Join(cleaned, ", "))
	}
	list("Evidence", op.Evidence)
	list("New memories", op.New)
	if len(op.Origins) > 0 {
		g.printf("      Origins:\n")
		for _, o := range op.Origins {
			line := strings.TrimSpace(cell(o.Source, 100) + " " + cell(o.URL, 300))
			if !o.At.IsZero() {
				line += " " + o.At.Local().Format(time.DateTime)
			}
			g.printf("        %s\n", line)
		}
	}
	body := func(label, text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		g.printf("      %s:\n", label)
		for _, l := range strings.Split(text, "\n") {
			if l = strings.TrimSpace(plain(l)); l != "" {
				g.printf("        %s\n", l)
			}
		}
	}
	body("Text", op.Content)
	body("Curator's text", op.Original)
}

func knowledgeCurateCmd(g *globals) *cobra.Command {
	var scope string
	cmd := &cobra.Command{
		Use: "curate", Args: cobra.NoArgs,
		Short: "Start a curator's pass over team memory now; a person approves what it proposes in the dashboard",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			raw, err := c.StartCuration(cmd.Context(), scope)
			if err != nil {
				return remoteErr(err)
			}
			var body struct {
				Proposal store.Curation `json:"proposal"`
				Session  store.Session  `json:"session"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				return infra(err)
			}
			g.printf("Proposal %s (%s) is being written by session %s\n", cell(body.Proposal.ID, 40), cell(body.Proposal.Scope, 60), cell(body.Session.ID, 40))
			g.printf("Follow the session: %s/sessions/%s\n", strings.TrimSuffix(g.server, "/"), url.PathEscape(body.Session.ID))
			g.printf("It waits for a person to approve or reject it in the dashboard: %s/memory/proposals/%s\n",
				strings.TrimSuffix(g.server, "/"), url.PathEscape(body.Proposal.ID))
			return nil
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "org", "whose memory: org or repo:<forge/owner/name>")
	return cmd
}
