package cli

import (
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/datadog"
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

func setupDatadogCmd(g *globals) *cobra.Command {
	var publicURL string
	cmd := &cobra.Command{
		Use: "datadog", Args: cobra.NoArgs,
		Short: "Print what to configure in Datadog and kojo.yaml for Error Tracking alerts",
		Long: `Print the steps that connect kōjō to Datadog Error Tracking: the keys kōjō
reads issues with, the webhook (its address, the hidden custom variable that
holds the secret, the header that sends it, and the payload), the kojo.yaml
section, how a service maps to a repository, and the monitor that sends
errors to kōjō.

Nothing is sent anywhere: the webhook and the monitor are made in Datadog by
someone who may edit integrations and monitors.`,
		Example: `  kojo setup datadog --public-url https://kojo.example.com`,
		RunE: func(*cobra.Command, []string) error {
			hook, err := alertHook(publicURL, "Datadog")
			if err != nil {
				return err
			}
			g.printf(`1. In Datadog, create an application key with the error_tracking_read
   permission (Organization Settings → Application Keys; a scoped key needs
   no other scope), and pick an API key of the organization
   (Organization Settings → API Keys).
2. Make a webhook secret of at least %d bytes:

     openssl rand -hex 32

3. In Integrations → Webhooks, add a custom variable, then a webhook:
     Custom variable:      KOJO_WEBHOOK_SECRET, the secret as its value,
                           "hide from view" ticked
     Webhook name:         kojo
     URL:                  %s
     Payload:              %s
     Custom headers:       {"%s": "$KOJO_WEBHOOK_SECRET"}
     Encode as form:       off
4. Add to kojo.yaml:

  alerts:
    datadog:
      site: %s   # the site of your Datadog organization, one of
      #   %s
      api_key: ${DD_API_KEY}
      app_key: ${DD_APP_KEY}
      webhook_secret: ${KOJO_DATADOG_WEBHOOK_SECRET}

5. Map each service to the repository of its code, in the repos object
   (PUT /api/v1/config/object, or kojo config apply):

  repos:
    github/acme/api:
      enabled: true
      alerts:
        - { source: datadog, project: checkout-api, environment: prod }

6. Create an Error Tracking monitor (Monitors → New Monitor → Error
   Tracking), a Multi Alert, set its group by to issue.id, service and env
   in the editor, and put @webhook-kojo in its message. Through the API or
   Terraform, a query such as this one is an example to check:

  error-tracking("service:checkout-api").source("backend").new().rollup("count").by("issue.id,service,env").last("1d") > 0

   Datadog documents Error Tracking queries grouped by issue.id alone, so
   compare it with the query of a monitor the editor made before relying
   on it.

   Each time a group fires, kōjō reads the issue, reproduces the error and
   opens a draft pull request.

kojo doctor checks the keys and that a repository takes the alerts.
`, config.MinWebhookSecret, hook, datadog.Payload, datadog.HeaderSecret,
				config.DefaultDatadogSite, strings.Join(config.DatadogSites(), ", "))
			return nil
		},
	}
	cmd.Flags().StringVar(&publicURL, "public-url", "", "kōjō's public URL (server.public_url), where Datadog sends webhooks")
	return cmd
}
