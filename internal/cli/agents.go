package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/client"
)

func agentsCmd(g *globals) *cobra.Command {
	var asJSON bool
	var repo string
	cmd := &cobra.Command{
		Use: "agents", GroupID: "use", Args: cobra.NoArgs,
		Short: "List the coding-agent engines that apply, with doctor's verdict",
		Long: `List the engines skills can run on: kojo, kōjō's own agent, and each
coding-agent CLI of settings/agents, with its model, the skills that run on
it, whether it is the default, and doctor's verdict (whether the provider
accepts the key). The server keeps a verdict for 60 seconds. --repo adds the
repository's own settings to the org's. Needs the operator role.

The command exits 0 when it could list, whatever doctor says of an engine.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			raw, err := c.Agents(cmd.Context(), repo)
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				g.println(strings.TrimSpace(string(raw)))
				return nil
			}
			var rows []struct {
				Engine  string   `json:"engine"`
				Model   string   `json:"model"`
				Version string   `json:"version"`
				Skills  []string `json:"skills"`
				Default bool     `json:"default"`
				Doctor  struct {
					Status string `json:"status"`
					Detail string `json:"detail"`
				} `json:"doctor"`
			}
			if err := json.Unmarshal(raw, &rows); err != nil {
				return infra(fmt.Errorf("read the engines: %w", err))
			}
			w := tabwriter.NewWriter(g.out, 0, 4, 2, ' ', 0)
			rowln(w, "ENGINE\tMODEL\tVERSION\tDEFAULT\tSKILLS\tDOCTOR")
			for _, r := range rows {
				def := ""
				if r.Default {
					def = "yes"
				}
				skills := make([]string, len(r.Skills))
				for i, s := range r.Skills {
					skills[i] = plain(s)
				}
				row(w, "%s\t%s\t%s\t%s\t%s\t%s: %s\n", plain(r.Engine), plain(r.Model), plain(r.Version), def,
					strings.Join(skills, ","), plain(r.Doctor.Status), plain(r.Doctor.Detail))
			}
			_ = w.Flush()
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's JSON")
	cmd.Flags().StringVar(&repo, "repo", "", "a repository (forge/owner/name): its settings over the org's")
	return cmd
}

func mcpServersCmd(g *globals) *cobra.Command {
	var asJSON bool
	var scope string
	cmd := &cobra.Command{
		Use: "servers", Args: cobra.NoArgs,
		Short: "List the external MCP servers that apply, with the tools they offer now",
		Long: `List the servers of settings/mcp that apply in --scope (org, or
repo:<forge>/<owner>/<name> for a repository's merged over the org's), with
the tools each url server offers now, read from the server. A server that
cannot be reached shows an error and no tools; a command server runs in a
session's sandbox and is not dialled. Needs the admin role.

Names and descriptions come from the servers: the table drops control
characters from them. --json prints them as they came.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			raw, err := c.MCPServers(cmd.Context(), scope)
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				g.println(strings.TrimSpace(string(raw)))
				return nil
			}
			var rows []serverView
			if err := json.Unmarshal(raw, &rows); err != nil {
				return infra(fmt.Errorf("read the servers: %w", err))
			}
			printServers(g.out, rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's JSON")
	cmd.Flags().StringVar(&scope, "scope", "org", "org or repo:<forge>/<owner>/<name>")
	return cmd
}

func mcpLoginsCmd(g *globals) *cobra.Command {
	var asJSON bool
	var scope string
	cmd := &cobra.Command{
		Use: "logins", Args: cobra.NoArgs,
		Short: "List the logins of MCP servers that sign in with OAuth or client credentials",
		Long: `List the login of each server of settings/mcp that signs in with OAuth or
client credentials: its status (connected, not_connected, needs_login or
no_key), the account, who connected it and when, and when its token expires.
--scope is org or repo:<forge>/<owner>/<name> (a repository's servers merged
over the org's); without it, the org's logins. Under "Logins without a
server:" come the stored logins that no server signs in with any more, with
the reason: of every scope without --scope, of that scope with it. Remove
one with kojo mcp logout. The last line says when kojo.yaml has no
secrets.key, without which no login is kept.

It reads what the server stored and asks no MCP server. No token or secret
is shown. Connecting a server is done in the dashboard (Settings › MCP).
Needs the admin role.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			l, err := c.MCPLogins(cmd.Context(), scope)
			if err != nil {
				return remoteErr(err)
			}
			if asJSON {
				g.println(strings.TrimSpace(string(l.Raw)))
				return nil
			}
			printLogins(g.out, l, scope)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's JSON")
	cmd.Flags().StringVar(&scope, "scope", "", "org or repo:<forge>/<owner>/<name>; empty for the org's logins and every scope's logins without a server")
	return cmd
}

// printLogins writes the logins of scope as a table, then the logins
// without a server, then a line when there is no secrets key.
func printLogins(out io.Writer, l *client.MCPLogins, scope string) {
	if len(l.Logins) == 0 {
		if scope == "" {
			scope = "org"
		}
		row(out, "no MCP server of %s signs in with OAuth or client credentials\n", plain(scope))
	} else {
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		rowln(w, "SERVER\tSCOPE\tSTATUS\tACCOUNT\tBY\tSINCE\tEXPIRES")
		for _, s := range l.Logins {
			row(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", cell(s.Server), cell(s.Scope), cell(s.Status), cell(s.Account),
				cell(s.ConnectedBy), when(s.ConnectedAt), when(s.Expiry))
		}
		_ = w.Flush()
	}
	if len(l.Leftovers) > 0 {
		rowln(out)
		rowln(out, "Logins without a server:")
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		rowln(w, "SERVER\tSCOPE\tBY\tSINCE\tREASON")
		for _, s := range l.Leftovers {
			row(w, "%s\t%s\t%s\t%s\t%s\n", cell(s.Server), cell(s.Scope), cell(s.ConnectedBy), when(s.ConnectedAt), cell(s.Reason))
		}
		_ = w.Flush()
	}
	if !l.SecretsKey {
		rowln(out)
		rowln(out, "no secrets key: set secrets.key in kojo.yaml")
	}
}

// cell is s for a table: plain, on one line, and - when empty.
func cell(s string) string {
	s = oneLine(plain(s), 80)
	if s == "" {
		return "-"
	}
	return s
}

// when is t in UTC for a table, and - when it is not set.
func when(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func mcpLogoutCmd(g *globals) *cobra.Command {
	scope := "org"
	cmd := &cobra.Command{
		Use: "logout <server>", Args: cobra.ExactArgs(1),
		Short: "Remove the login of an MCP server and revoke its tokens",
		Long: `Remove the login of the MCP server called <server> kept under --scope (org,
the default, or repo:<forge>/<owner>/<name>), a login without a server
included, and revoke its tokens at the provider where it has a revocation
endpoint. It says whether they were revoked. Sessions then cannot call the
server until an admin connects it again in the dashboard (Settings › MCP).
No login of that name exits 1. Needs the admin role.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			server := args[0]
			if scope == "" {
				scope = "org"
			}
			revoked, err := c.MCPLogout(cmd.Context(), scope, server)
			if err != nil {
				return remoteErr(err)
			}
			if revoked {
				g.printf("removed the login of %s (%s); its tokens were revoked at the provider\n", server, scope)
			} else {
				g.printf("removed the login of %s (%s); they were not revoked at the provider\n", server, scope)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&scope, "scope", scope, "org or repo:<forge>/<owner>/<name>")
	return cmd
}

// serverView is a server of GET /mcp/servers as the table reads it.
type serverView struct {
	Name         string   `json:"name"`
	URL          string   `json:"url"`
	Command      []string `json:"command"`
	ToolsAllowed []string `json:"tools_allowed"`
	Skills       []string `json:"skills"`
	Live         []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		ReadOnly    bool   `json:"read_only"`
		Destructive bool   `json:"destructive"`
	} `json:"live"`
	Error string `json:"error"`
}

func printServers(out io.Writer, rows []serverView) {
	if len(rows) == 0 {
		rowln(out, "no MCP servers")
		return
	}
	for i, s := range rows {
		if i > 0 {
			rowln(out)
		}
		where := s.URL
		if where == "" {
			where = strings.Join(s.Command, " ")
		}
		row(out, "%s  %s\n", plain(s.Name), plain(where))
		row(out, "  allowed: %s; skills: %s\n", joinPlain(s.ToolsAllowed), joinPlain(s.Skills))
		switch {
		case s.Error != "":
			row(out, "  error: %s\n", plain(s.Error))
		case s.Live == nil:
			rowln(out, "  tools: not listed (runs in a session's sandbox)")
		case len(s.Live) == 0:
			rowln(out, "  tools: none")
		default:
			w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			for _, t := range s.Live {
				var flags []string
				if t.ReadOnly {
					flags = append(flags, "read-only")
				}
				if t.Destructive {
					flags = append(flags, "destructive")
				}
				row(w, "  %s\t%s\t%s\n", plain(t.Name), strings.Join(flags, " "), oneLine(plain(t.Description), 80))
			}
			_ = w.Flush()
		}
	}
}

func joinPlain(l []string) string {
	if len(l) == 0 {
		return "-"
	}
	parts := make([]string, len(l))
	for i, p := range l {
		parts[i] = plain(p)
	}
	return strings.Join(parts, ",")
}

var terminalEscapes = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-_]`)

// plain makes text from outside fit for a terminal: escape sequences are
// removed and any other control or format character becomes a space.
func plain(s string) string {
	s = terminalEscapes.ReplaceAllString(s, "")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
}

// oneLine is s on one line of at most n characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-3]) + "..."
	}
	return s
}
