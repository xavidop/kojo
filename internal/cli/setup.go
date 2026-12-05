package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/surfaces/discord"
	"github.com/xavidop/kojo/internal/surfaces/github"
	"github.com/xavidop/kojo/internal/surfaces/slack"
)

func setupCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "setup", GroupID: "setup", Short: "Create the GitHub App, the Slack app, the Teams app package, the Discord invite, the tracker webhooks, the Sentry integration or the Datadog webhook kōjō acts through"}
	cmd.AddCommand(setupGitHubCmd(g), setupSlackCmd(g))
	cmd.AddCommand(setupDiscordCmd(g))
	cmd.AddCommand(setupTeamsCmd(g))
	cmd.AddCommand(setupLinearCmd(g), setupJiraCmd(g), setupAsanaCmd(g))
	cmd.AddCommand(setupSentryCmd(g), setupDatadogCmd(g))
	return cmd
}

// manifestPage posts the app manifest to GitHub from the user's browser.
var manifestPage = template.Must(template.New("manifest").Parse(`<!doctype html>
<meta charset="utf-8"><title>kōjō — create the GitHub App</title>
<body style="font: 16px system-ui; margin: 4rem auto; max-width: 34rem">
<h1>Create the kōjō GitHub App</h1>
<p>This sends the app's manifest to GitHub. You review and confirm it there; GitHub then sends its credentials back to this terminal.</p>
<form method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button type="submit" style="font: inherit; padding: .6rem 1rem">Continue to GitHub</button>
</form>`))

// ManifestResult is what the manifest flow's callback got from GitHub.
type ManifestResult struct {
	Creds *github.AppCredentials
	Err   error
}

// manifestHandler serves the manifest flow on local, the loopback address
// it listens on: the page that hands the manifest to GitHub, and the
// callback GitHub sends the browser back to, which exchanges the code for
// the app's credentials and sends them to done. Only a callback that
// carries the flow's state is exchanged.
//
// Both answer requests made to local only. A web page whose name its owner
// points at 127.0.0.1 (DNS rebinding) reaches this server from the user's
// browser as same-origin: without the Host check it could read the state
// from the first page and send the callback the code of an app its owner
// created, which kōjō would then be configured as.
func manifestHandler(local, state, action string, manifest []byte,
	exchange func(ctx context.Context, code string) (*github.AppCredentials, error), done chan<- ManifestResult) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = manifestPage.Execute(w, map[string]string{"Action": action, "Manifest": string(manifest)})
	})
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(state)) != 1 {
			http.Error(w, "state does not match: start again", http.StatusBadRequest)
			return
		}
		creds, err := exchange(r.Context(), r.URL.Query().Get("code"))
		if err != nil {
			http.Error(w, "GitHub refused the code. See the terminal.", http.StatusBadGateway)
		} else {
			rowln(w, "The GitHub App was created. You can close this tab and return to the terminal.")
		}
		select {
		case done <- ManifestResult{creds, err}:
		default:
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != local {
			http.Error(w, "this page is served at http://"+local+" only", http.StatusMisdirectedRequest)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func setupGitHubCmd(g *globals) *cobra.Command {
	var publicURL, org, baseURL, name, outDir string
	var public bool
	cmd := &cobra.Command{
		Use: "github", Args: cobra.NoArgs,
		Short: "Register kōjō as a GitHub App through the manifest flow",
		Long: `Create the GitHub App kōjō acts as, with exactly the permissions and webhook
events it needs. The command serves a page on localhost and prints its
address: open it, and it hands the app's manifest to GitHub. After you confirm
it there, GitHub sends the app's ID, private key and webhook secret back, and
they are written to files only you can read.

Nothing is sent anywhere but github.com (or your Enterprise Server), and no
secret is printed.`,
		Example: `  kojo setup github --public-url https://kojo.example.com
  kojo setup github --public-url https://kojo.example.com --org acme
  kojo setup github --public-url https://kojo.example.com --base-url https://ghe.example.com/api/v3`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if publicURL == "" {
				return usage("--public-url is required: it is where GitHub sends webhooks")
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return infra(err)
			}
			local := "http://" + ln.Addr().String()
			manifest, err := github.Manifest(publicURL, github.ManifestOptions{Name: name, RedirectURL: local + "/callback", Public: public})
			if err != nil {
				return usage("%v", err)
			}
			stateBytes := make([]byte, 16)
			_, _ = rand.Read(stateBytes)
			state := hex.EncodeToString(stateBytes)
			action, err := github.ManifestFormURL(baseURL, org, state)
			if err != nil {
				return usage("%v", err)
			}

			done := make(chan ManifestResult, 1)
			exchange := func(ctx context.Context, code string) (*github.AppCredentials, error) {
				return github.ExchangeManifestCode(ctx, baseURL, code)
			}
			mux := manifestHandler(ln.Addr().String(), state, action, manifest, exchange, done)
			srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
			go func() { _ = srv.Serve(ln) }()
			defer func() {
				sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = srv.Shutdown(sctx)
			}()

			g.printf("Open this page in your browser to create the GitHub App:\n\n  %s/\n\nWaiting for GitHub (10 minutes)…\n", local)
			var res ManifestResult
			select {
			case res = <-done:
			case <-cmd.Context().Done():
				return failed("cancelled")
			case <-time.After(10 * time.Minute):
				return failed("timed out waiting for GitHub")
			}
			if res.Err != nil {
				return failed("exchange the manifest code: %v", res.Err)
			}
			c := res.Creds
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				return failed("%v", err)
			}
			if abs, err := filepath.Abs(outDir); err == nil {
				outDir = abs // kojo.yaml needs a path that does not depend on where kōjō starts
			}
			keyFile := filepath.Join(outDir, "github-app.pem")
			envFile := filepath.Join(outDir, "github-app.env")
			if err := writePrivate(keyFile, []byte(c.PrivateKey)); err != nil {
				return failed("%v", err)
			}
			envBody := fmt.Sprintf("GITHUB_APP_ID=%s\nGITHUB_WEBHOOK_SECRET=%s\n", c.AppID, c.WebhookSecret)
			if err := writePrivate(envFile, []byte(envBody)); err != nil {
				return failed("%v", err)
			}
			g.printf(`
Created the GitHub App %q (ID %s).

  private key      %s
  ID and secret    %s   (GITHUB_APP_ID, GITHUB_WEBHOOK_SECRET)

Add to kojo.yaml:

  forges:
    github:
      app_id: ${GITHUB_APP_ID}
      private_key_file: %s
      webhook_secret: ${GITHUB_WEBHOOK_SECRET}%s

Then install the app on the repositories kōjō should work on:

  %s/installations/new

and enable those repositories in the dashboard (Settings → Repositories).
Run kojo doctor afterwards: it checks the app's permissions and that each
enabled repository's default branch is protected.
`, firstNonEmpty(c.Name, c.Slug), c.AppID, keyFile, envFile, keyFile, baseURLLine(baseURL), strings.TrimSuffix(c.HTMLURL, "/"))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&publicURL, "public-url", "", "kōjō's public URL (server.public_url), where GitHub sends webhooks")
	f.StringVar(&org, "org", "", "create the app in this organization instead of your user account")
	f.StringVar(&baseURL, "base-url", "", "API root of a GitHub Enterprise Server (https://ghe.example.com/api/v3)")
	f.StringVar(&name, "name", "", "name of the app (default kojo)")
	f.BoolVar(&public, "public", false, "let other accounts install the app (default: only its owner)")
	f.StringVar(&outDir, "out", "secrets", "directory the private key and the env file are written to")
	return cmd
}

func baseURLLine(base string) string {
	if base == "" {
		return ""
	}
	return "\n      base_url: " + base
}

func setupSlackCmd(g *globals) *cobra.Command {
	var publicURL, mode, outFile string
	cmd := &cobra.Command{
		Use: "slack", Args: cobra.NoArgs,
		Short: "Print the Slack app manifest kōjō needs",
		Long: `Print the manifest of kōjō's Slack app: the bot scopes, the events and the
interactivity settings. Create the app from it at api.slack.com/apps (Create
New App → From a manifest), install it to the workspace, and put its tokens
in the environment kojo.yaml reads.

Socket mode (the default) needs no public ingress: kōjō connects out to
Slack. HTTP mode needs --public-url.`,
		RunE: func(*cobra.Command, []string) error {
			if mode == "http" && publicURL == "" {
				return usage("--public-url is required in http mode")
			}
			b, err := slack.Manifest(publicURL, mode)
			if err != nil {
				return usage("%v", err)
			}
			if outFile != "" && outFile != "-" {
				if err := os.WriteFile(outFile, b, 0o644); err != nil {
					return failed("%v", err)
				}
				g.eprintf("wrote %s\n", outFile)
			} else {
				_, _ = g.out.Write(b)
			}
			tokens := "bot_token: ${SLACK_BOT_TOKEN}\n      app_token: ${SLACK_APP_TOKEN}      # app-level token with connections:write"
			if mode == "http" {
				tokens = "bot_token: ${SLACK_BOT_TOKEN}\n      signing_secret: ${SLACK_SIGNING_SECRET}"
			}
			g.eprintf(`
1. https://api.slack.com/apps → Create New App → From a manifest → paste the manifest above.
2. Install the app to your workspace.
3. Add to kojo.yaml:

  chat:
    slack:
      mode: %s
      %s

4. Give the people who may approve pull requests and merges the operator role
   in the dashboard (Settings → Access): approvals in Slack are checked against it.
`, mode, tokens)
			return nil
		},
	}
	cmd.Flags().StringVar(&publicURL, "public-url", "", "kōjō's public URL, for http mode")
	cmd.Flags().StringVar(&mode, "mode", "socket", "socket or http")
	cmd.Flags().StringVarP(&outFile, "output", "o", "", "write the manifest to this file instead of stdout")
	return cmd
}

func setupDiscordCmd(g *globals) *cobra.Command {
	var applicationID, guildID string
	cmd := &cobra.Command{
		Use: "discord", Args: cobra.NoArgs,
		Short: "Print the URL that invites kōjō's Discord bot to a server",
		Long: `Print the URL that adds kōjō's bot to a Discord server: the bot scope with
the permissions kōjō needs (View Channel, Send Messages, Send Messages in
Threads, Read Message History). Open it as someone who may manage the
server.

kōjō connects out to Discord's gateway, so the bot needs no public ingress
and no privileged gateway intent.`,
		RunE: func(*cobra.Command, []string) error {
			if applicationID == "" {
				return usage("--application-id is required (the application's General Information page shows it)")
			}
			link, err := discord.InviteURL(applicationID, guildID)
			if err != nil {
				return usage("%v", err)
			}
			g.printf("%s\n", link)
			server := guildID
			if server == "" {
				server = "<server ID>"
			}
			g.eprintf(`
1. https://discord.com/developers/applications → your application → Bot:
   reset the token and keep it, and turn Public Bot off. Leave the
   privileged gateway intents off.
2. Open the URL above and add the bot to your server.
3. Add to kojo.yaml (IDs: turn on Developer Mode in Discord's Advanced
   settings, then right-click a server, role or user → Copy ID):

  chat:
    discord:
      bot_token: ${DISCORD_BOT_TOKEN}
      application_id: "%s"
      guild_id: "%s"
      roles:
        "<role ID>": operator    # who may start work and approve

4. kojo doctor checks the token, the server and the role IDs.
`, applicationID, server)
			return nil
		},
	}
	cmd.Flags().StringVar(&applicationID, "application-id", "", "the Discord application's ID")
	cmd.Flags().StringVar(&guildID, "guild-id", "", "preselect this server on Discord's page")
	return cmd
}

// writePrivate writes a file only its owner can read: a private key, a
// webhook secret, a report. os.WriteFile keeps the mode of a file it
// replaces, so a file someone left readable by everyone would stay that way
// with the secret in it. The data goes into a new file of mode 0600 in the
// same directory, which is then renamed over the old one.
func writePrivate(path string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if err = f.Chmod(0o600); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
