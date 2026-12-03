package cli

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/surfaces/asana"
)

// trackerHook checks --public-url and returns the webhook address of a
// tracker. Linear, Jira and Asana deliver only to public https URLs.
func trackerHook(publicURL, name string) (string, error) {
	if publicURL == "" {
		return "", usage("--public-url is required: it is where %s sends webhooks", name)
	}
	u, err := url.Parse(publicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", usage("--public-url %q is not an https URL: the tracker delivers webhooks over https only", publicURL)
	}
	return strings.TrimRight(publicURL, "/") + "/webhooks/" + strings.ToLower(name), nil
}

func setupLinearCmd(g *globals) *cobra.Command {
	var publicURL string
	cmd := &cobra.Command{
		Use: "linear", Args: cobra.NoArgs,
		Short: "Print what to configure in Linear and kojo.yaml for Linear issues",
		Long: `Print the steps that connect kōjō to a Linear workspace: the Linear user
kōjō acts as and its API key, the webhook (its address and events), the
kojo.yaml section, and how a team or project maps to a repository.

Nothing is sent anywhere: Linear's webhooks are created in Linear's settings
by a workspace admin.`,
		Example: `  kojo setup linear --public-url https://kojo.example.com`,
		RunE: func(*cobra.Command, []string) error {
			hook, err := trackerHook(publicURL, "Linear")
			if err != nil {
				return err
			}
			g.printf(`1. Add the Linear user kōjō acts as to the workspace (an account of its
   own, so that assigning an issue to it or mentioning it means kōjō), sign in
   as it, and create a personal API key: Settings → Security & access →
   Personal API keys.
2. As a workspace admin, create a webhook: Settings → API → Webhooks →
   New webhook.
     URL:                %s
     Data change events: Issues, Comments
     Teams:              all public teams, or the ones kōjō works for
   Keep the signing secret Linear shows on the webhook's page.
3. Add to kojo.yaml:

  trackers:
    linear:
      api_key: ${LINEAR_API_KEY}
      webhook_secret: ${LINEAR_WEBHOOK_SECRET}
      labels: [kojo]          # optional: adding this label also starts work

4. Map each team (by its key) or project to the repository its issues are
   about, in the repos object (dashboard: Settings → Repositories):

  repos:
    github/acme/api:
      enabled: true
      tickets:
        - { tracker: linear, team: ENG }

5. Give the people who may have kōjō change code the operator role in the
   rbac object, under the email they sign in to Linear with. Anyone else's
   issues get read-only answers.

kojo doctor checks the API key and that a repository takes the issues.
`, hook)
			return nil
		},
	}
	cmd.Flags().StringVar(&publicURL, "public-url", "", "kōjō's public URL (server.public_url), where Linear sends webhooks")
	return cmd
}

func setupJiraCmd(g *globals) *cobra.Command {
	var publicURL, site string
	cmd := &cobra.Command{
		Use: "jira", Args: cobra.NoArgs,
		Short: "Print what to configure in Jira Cloud and kojo.yaml for Jira issues",
		Long: `Print the steps that connect kōjō to a Jira Cloud site: the Atlassian
account kōjō acts as and its API token, the webhook with its secret (its
address and events), the kojo.yaml section, how a project maps to a
repository, and how people get a role.

Nothing is sent anywhere: the webhook is created in Jira's settings by a Jira
admin.`,
		Example: `  kojo setup jira --public-url https://kojo.example.com --site https://acme.atlassian.net`,
		RunE: func(*cobra.Command, []string) error {
			hook, err := trackerHook(publicURL, "Jira")
			if err != nil {
				return err
			}
			hooks, baseURL := "Jira settings → System → WebHooks", "https://<site>.atlassian.net"
			if site != "" {
				u, err := url.Parse(site)
				if err != nil || u.Scheme != "https" || u.Host == "" {
					return usage("--site %q is not an https URL such as https://acme.atlassian.net", site)
				}
				baseURL = strings.TrimRight(site, "/")
				hooks = baseURL + "/plugins/servlet/webhooks"
			}
			g.printf(`1. Create the Atlassian account kōjō acts as (an account of its own, so that
   assigning an issue to it or mentioning it means kōjō). In each project it
   works on it needs Browse projects and Add comments, and Transition issues
   if kojo.yaml sets status. Sign in as it and create an API token without
   scopes: https://id.atlassian.com/manage-profile/security/api-tokens
2. As a Jira admin, create a webhook (%s):
     URL:    %s
     Secret: Generate secret, and keep it. kōjō refuses unsigned deliveries.
     Events: Issue created, Issue updated, Comment created
     JQL:    optional, such as project in (PAY, WEB)
3. Add to kojo.yaml:

  trackers:
    jira:
      base_url: %s
      email: ${JIRA_EMAIL}            # the account of the API token
      api_token: ${JIRA_API_TOKEN}
      webhook_secret: ${JIRA_WEBHOOK_SECRET}
      labels: [kojo]                  # optional: adding this label also starts work
      users:                          # Atlassian account ID: email in the rbac object
        "<account ID>": alice@example.com

   Jira gives a bot no email it can rely on, so a person's role comes from
   users: map the account IDs of the people who may have kōjō change code to
   their entries in the rbac object. Anyone else's issues get read-only
   answers. An account ID is the last part of the address of the person's
   profile in Jira.
4. Map each project (by its key) to the repository its issues are about, in
   the repos object (dashboard: Settings → Repositories):

  repos:
    github/acme/payments:
      enabled: true
      tickets:
        - { tracker: jira, project: PAY }

kojo doctor checks the API token and that a repository takes the issues.
`, hooks, hook, baseURL)
			return nil
		},
	}
	cmd.Flags().StringVar(&publicURL, "public-url", "", "kōjō's public URL (server.public_url), where Jira sends webhooks")
	cmd.Flags().StringVar(&site, "site", "", "the Jira Cloud site, https://<site>.atlassian.net")
	return cmd
}

var asanaGIDRE = regexp.MustCompile(`^[0-9]+$`)

func setupAsanaCmd(g *globals) *cobra.Command {
	var publicURL, outDir, apiURL string
	var projects []string
	cmd := &cobra.Command{
		Use: "asana", Args: cobra.NoArgs,
		Short: "Create the Asana webhooks kōjō needs, one per project, and write their secrets",
		Long: `Without --project, print the steps that connect kōjō to an Asana workspace.

With --project, create a webhook on each project, delivering to
<public-url>/webhooks/asana the events kōjō uses: a task's assignee changed,
and a comment added. Asana sends a handshake to that address while it
creates the webhook, so kōjō must already be serving there with
trackers.asana configured; it answers the handshake. Asana returns each
webhook's secret once, in its answer to the creation: the secrets are written
to a file only you can read, and none is printed.

The token is read from ASANA_TOKEN: the token kōjō acts with, since a
webhook belongs to the token that created it.`,
		Example: `  kojo setup asana --public-url https://kojo.example.com
  ASANA_TOKEN=... kojo setup asana --public-url https://kojo.example.com --project 1209876543210`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			hook, err := trackerHook(publicURL, "Asana")
			if err != nil {
				return err
			}
			if len(projects) == 0 {
				g.printf(`1. Create the Asana user kōjō acts as (an account of its own, invited to the
   projects it works on) and a personal access token for it, or a service
   account's token.
2. Add to kojo.yaml, and start kōjō:

  trackers:
    asana:
      token: ${ASANA_TOKEN}

3. With kōjō serving at %s, create a webhook per project
   (the project ID is the number in its address):

  ASANA_TOKEN=... kojo setup asana --public-url %s --project <project ID>

   and add the secrets it writes to webhook_secrets.
4. Map each project to the repository its tasks are about, in the repos
   object (dashboard: Settings → Repositories):

  repos:
    github/acme/web:
      enabled: true
      tickets:
        - { tracker: asana, project: "<project ID>" }

5. Asana does not say whether the email it reports was verified, so a
   person's role comes from users: map the user IDs of the people who may
   have kōjō change code to their entries in the rbac object. Anyone else's
   tasks get read-only answers.

kojo doctor checks the token, the webhook secrets and that a repository takes
the tasks.
`, hook, strings.TrimRight(publicURL, "/"))
				return nil
			}
			token := os.Getenv("ASANA_TOKEN")
			if token == "" {
				return usage("ASANA_TOKEN is not set: it is the token kōjō acts with, which the webhooks belong to")
			}
			for _, p := range projects {
				if !asanaGIDRE.MatchString(p) {
					return usage("--project %q is not an Asana project ID (the number in the project's address)", p)
				}
			}
			// The secrets of the webhooks made before a failure are
			// written too: Asana never shows them again.
			var lines, refs []string
			var createErr error
			for i, p := range projects {
				wh, err := asana.CreateWebhook(cmd.Context(), apiURL, token, p, hook)
				if err != nil {
					createErr = fmt.Errorf("create the webhook of project %s: %w", p, err)
					break
				}
				name := fmt.Sprintf("ASANA_WEBHOOK_SECRET_%d", i+1)
				lines = append(lines, fmt.Sprintf("# project %s, webhook %s\n%s=%s\n", p, wh.GID, name, wh.Secret))
				refs = append(refs, "${"+name+"}")
			}
			if len(lines) == 0 {
				return failed("%v", createErr)
			}
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				return failed("%v", err)
			}
			envFile := filepath.Join(outDir, "asana-webhooks.env")
			if abs, err := filepath.Abs(envFile); err == nil {
				envFile = abs
			}
			if err := os.WriteFile(envFile, []byte(strings.Join(lines, "")), 0o600); err != nil {
				return failed("%v", err)
			}
			g.printf(`Created %d webhook(s) delivering to %s.
Their secrets are in %s (mode 0600).

Load that file into kōjō's environment and add the secrets to kojo.yaml:

  trackers:
    asana:
      token: ${ASANA_TOKEN}
      webhook_secrets: [%s]

Until then kōjō refuses the webhooks' deliveries, and Asana deletes a webhook
whose deliveries fail for 24 hours.
`, len(lines), hook, envFile, strings.Join(refs, ", "))
			if createErr != nil {
				return failed("%v", createErr)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&publicURL, "public-url", "", "kōjō's public URL (server.public_url), where Asana sends webhooks")
	f.StringSliceVar(&projects, "project", nil, "an Asana project ID to create a webhook on (repeatable)")
	f.StringVar(&outDir, "out", "secrets", "directory the webhook secrets are written to")
	f.StringVar(&apiURL, "api-url", "", "Asana's API (default https://app.asana.com/api/1.0)")
	_ = f.MarkHidden("api-url")
	return cmd
}
