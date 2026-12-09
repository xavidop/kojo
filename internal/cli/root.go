// Package cli is the kojo command line: the server and the proxy, the
// commands that drive a running server (run, sessions, eval, config), and
// the ones that work on files (doctor, setup, skills validate, schema).
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/client"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/version"
)

// Exit codes: 0 ok; 1 the thing asked for failed (a session, an eval, a
// doctor check); 2 usage or configuration; 3 infrastructure (the server or
// the database cannot be reached).
const (
	ExitOK     = 0
	ExitFailed = 1
	ExitUsage  = 2
	ExitInfra  = 3
)

// exitError carries an exit code through cobra.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func failed(format string, a ...any) error {
	return &exitError{ExitFailed, fmt.Errorf(format, a...)}
}
func usage(format string, a ...any) error { return &exitError{ExitUsage, fmt.Errorf(format, a...)} }
func infra(err error) error               { return &exitError{ExitInfra, err} }

// globals are the root command's persistent flags.
type globals struct {
	configPath string
	server     string
	token      string
	logLevel   string
	logFormat  string
	out        io.Writer
	errOut     io.Writer
}

func (g *globals) logger() *slog.Logger {
	var level slog.Level
	if err := level.UnmarshalText([]byte(g.logLevel)); err != nil {
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if g.logFormat == "json" {
		return slog.New(slog.NewJSONHandler(g.errOut, opts))
	}
	return slog.New(slog.NewTextHandler(g.errOut, opts))
}

// The CLI's output goes to a terminal or a pipe; a failed write there has
// nowhere to be reported, so these helpers drop it deliberately.
func (g *globals) printf(format string, a ...any)  { _, _ = fmt.Fprintf(g.out, format, a...) }
func (g *globals) println(a ...any)                { _, _ = fmt.Fprintln(g.out, a...) }
func (g *globals) eprintf(format string, a ...any) { _, _ = fmt.Fprintf(g.errOut, format, a...) }
func (g *globals) eprintln(a ...any)               { _, _ = fmt.Fprintln(g.errOut, a...) }

// row and rowln write a line of a table.
func row(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
func rowln(w io.Writer, a ...any)              { _, _ = fmt.Fprintln(w, a...) }

// boot loads kojo.yaml.
func (g *globals) boot() (*config.Boot, error) {
	b, err := config.Load(g.configPath)
	if err != nil {
		return nil, &exitError{ExitUsage, err}
	}
	return b, nil
}

// client returns the API client of the server named by --server.
func (g *globals) client() (*client.Client, error) {
	c, err := client.New(g.server, g.token)
	if err != nil {
		return nil, usage("%v", err)
	}
	return c, nil
}

// remoteErr maps an API error to an exit code.
func remoteErr(err error) error {
	var apiErr *client.Error
	if errors.As(err, &apiErr) {
		if apiErr.Status >= 500 {
			return infra(err)
		}
		return failed("%v", err)
	}
	return infra(err)
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// New builds the root command.
func New(out, errOut io.Writer) *cobra.Command {
	g := &globals{out: out, errOut: errOut}
	root := &cobra.Command{
		Use:   "kojo",
		Short: "kōjō — an open-source, self-hosted software factory",
		Long: `kōjō is a software factory you run yourself: autonomous agents that build
features, fix bugs, review pull requests, audit security and keep codebases
healthy on a schedule. One Go binary plus Postgres, any model, and what "done"
means defined as code in your repositories.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version.String(),
	}
	root.SetOut(out)
	root.SetErr(errOut)
	pf := root.PersistentFlags()
	pf.StringVarP(&g.configPath, "config", "f", env("KOJO_CONFIG", "kojo.yaml"), "deployment config file (env KOJO_CONFIG)")
	pf.StringVar(&g.server, "server", env("KOJO_SERVER", "http://localhost:8080"), "URL of the kōjō server, for the commands that talk to one (env KOJO_SERVER)")
	pf.StringVar(&g.token, "token", os.Getenv("KOJO_TOKEN"), "API token (env KOJO_TOKEN)")
	pf.StringVar(&g.logLevel, "log-level", env("KOJO_LOG_LEVEL", "info"), "debug, info, warn or error")
	pf.StringVar(&g.logFormat, "log-format", env("KOJO_LOG_FORMAT", "text"), "text or json")

	root.AddGroup(&cobra.Group{ID: "run", Title: "Run kōjō:"}, &cobra.Group{ID: "use", Title: "Use a running kōjō:"},
		&cobra.Group{ID: "setup", Title: "Set up and check:"})
	root.AddCommand(
		serveCmd(g), proxyCmd(g), migrateCmd(g),
		runCmd(g), sessionsCmd(g), campaignsCmd(g), knowledgeCmd(g), limitsCmd(g), agentsCmd(g), evalCmd(g), configCmd(g), skillsCmd(g), mcpCmd(g),
		doctorCmd(g), setupCmd(g), schemaCmd(g), versionCmd(g),
	)
	return root
}

// Main runs the CLI and returns the process exit code.
func Main(args []string, out, errOut io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := New(out, errOut)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return ExitOK
	}
	var ee *exitError
	code := ExitUsage
	if errors.As(err, &ee) {
		code = ee.code
	} else if !isUsageError(err) {
		code = ExitFailed
	}
	_, _ = fmt.Fprintln(errOut, "kojo:", err)
	return code
}

// isUsageError recognizes cobra's own complaints about flags and arguments.
func isUsageError(err error) bool {
	msg := err.Error()
	for _, p := range []string{"unknown command", "unknown flag", "unknown shorthand", "accepts ", "requires ", "invalid argument", "flag needs an argument", "required flag"} {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

func versionCmd(g *globals) *cobra.Command {
	return &cobra.Command{Use: "version", Short: "Print the version", GroupID: "setup", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			g.println("kojo", version.String())
			return nil
		}}
}
