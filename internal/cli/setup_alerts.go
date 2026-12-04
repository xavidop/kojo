package cli

import (
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

// alertHook checks --public-url and returns the webhook address of an alert
// source. kojo.yaml needs an https server.public_url for alerts outside dev.
func alertHook(publicURL, name string) (string, error) {
	if publicURL == "" {
		return "", usage("--public-url is required: it is where %s sends webhooks", name)
	}
	u, err := url.Parse(publicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", usage("--public-url %q is not an https URL: alerts need an https server.public_url", publicURL)
	}
	return strings.TrimRight(publicURL, "/") + "/webhooks/" + strings.ToLower(name), nil
}

func setupSentryCmd(g *globals) *cobra.Command {
	var publicURL string
	cmd := &cobra.Command{
		Use: "sentry", Args: cobra.NoArgs,
		Short: "Print what to configure in Sentry and kojo.yaml for production alerts",
		Long: `Print the steps that connect kōjō to a Sentry organization: the internal
integration (its webhook, the alert rule action, its permissions, its Client
Secret and token), the kojo.yaml section, how a project maps to a repository,
and the alert rule that sends errors to kōjō.

Nothing is sent anywhere: the integration is created in Sentry's settings by
an organization owner or manager.`,
		Example: `  kojo setup sentry --public-url https://kojo.example.com`,
		RunE: func(*cobra.Command, []string) error {
			hook, err := alertHook(publicURL, "Sentry")
			if err != nil {
				return err
			}
			g.printf(`1. In Sentry, create an internal integration: Settings → Developer
   Settings → Create New Integration → Internal Integration.
     Name:                 kōjō
     Webhook URL:          %s
     Alert Rule Action:    on
     Permissions:          Issue & Event: Read, Project: Read; nothing else
     Webhooks:             none (kōjō takes alert rule actions only)
2. Save it. Keep the Client Secret from its Credentials, and the token Sentry
   created with it (Settings → Developer Settings → kōjō → Tokens).
3. Add to kojo.yaml:

  alerts:
    sentry:
      org: <organization slug>
      client_secret: ${SENTRY_CLIENT_SECRET}
      token: ${SENTRY_TOKEN}
      # base_url: https://de.sentry.io   # a region's or a self-hosted install's

4. Map each Sentry project (by its slug) to the repository of its code, in
   the repos object (PUT /api/v1/config/object, or kojo config apply):

  repos:
    github/acme/api:
      enabled: true
      alerts:
        - { source: sentry, project: api, environment: production }

5. In the project's issue alert rule (Alerts → Create Alert → Issues), add
   the action that sends a notification through the kōjō integration. Each
   time the rule fires, kōjō reproduces the error and opens a draft pull
   request.

kojo doctor checks the token and that a repository takes the alerts.
`, hook)
			return nil
		},
	}
	cmd.Flags().StringVar(&publicURL, "public-url", "", "kōjō's public URL (server.public_url), where Sentry sends webhooks")
	return cmd
}
