package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
)

// sessionReportCmd is kojo sessions report: a link to a session's
// shareable report, the report as a file, or the end of its links.
func sessionReportCmd(g *globals) *cobra.Command {
	var htmlFile string
	var ttl time.Duration
	var revoke bool
	cmd := &cobra.Command{
		Use: "report <session>", Args: cobra.ExactArgs(1),
		Short: "Print a link to a session's read-only report, or write the report to a file",
		Long: "Print a link to a read-only, redacted report of a session that anyone with the link can open without signing in: " +
			"its tool calls and commands, the goal critic's verdict, the risk assessment and the change with the step that wrote " +
			"each block. settings/reports decides which sessions may have one (by default those on public repositories); a " +
			"confidential session never has one. --html writes the same page to a file instead of making a link. --revoke ends " +
			"every link made so far (admin role).",
		RunE: func(cmd *cobra.Command, args []string) error {
			if revoke && (htmlFile != "" || ttl != 0) {
				return usage("--revoke cannot be combined with --html or --ttl")
			}
			if htmlFile != "" && ttl != 0 {
				return usage("--ttl is for a link; --html writes a file that does not expire")
			}
			if ttl < 0 {
				return usage("--ttl must be positive")
			}
			c, err := g.client()
			if err != nil {
				return err
			}
			id := args[0]
			switch {
			case revoke:
				if err := c.RevokeReports(cmd.Context(), id); err != nil {
					return remoteErr(err)
				}
				g.printf("every link to the report of %s made so far is revoked\n", id)
				return nil
			case htmlFile != "":
				page, err := c.ReportHTML(cmd.Context(), id)
				if err != nil {
					return remoteErr(err)
				}
				if htmlFile == "-" {
					_, err = g.out.Write(page)
					return err
				}
				if err := os.WriteFile(htmlFile, page, 0o600); err != nil {
					return failed("write %s: %v", htmlFile, err)
				}
				g.printf("wrote the report of %s to %s\n", id, htmlFile)
				return nil
			}
			l, err := c.ShareReport(cmd.Context(), id, ttl)
			if err != nil {
				return remoteErr(err)
			}
			// The link alone on standard output, for scripts.
			g.println(l.URL)
			_, _ = fmt.Fprintf(g.errOut, "anyone with this link can read the report until %s\n", l.ExpiresAt.Local().Format("2006-01-02 15:04 MST"))
			return nil
		},
	}
	cmd.Flags().StringVar(&htmlFile, "html", "", "write the report page to this file (- for standard output) instead of making a link")
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "how long the link works, at most what settings/reports allows (default: that)")
	cmd.Flags().BoolVar(&revoke, "revoke", false, "end every link to the session's report made so far (admin role)")
	return cmd
}
