package cli

import (
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/xavidop/kojo/internal/surfaces/teams"
)

func setupTeamsCmd(g *globals) *cobra.Command {
	var (
		appID, publicURL, tenantID, outFile string
		opts                                teams.PackageOptions
	)
	cmd := &cobra.Command{
		Use: "teams", Args: cobra.NoArgs,
		Short: "Write the Microsoft Teams app package kōjō's bot is installed from",
		Long: `Write the Teams app package of kōjō's bot: a zip with manifest.json and the
two icons Teams requires. Uploading it to Teams installs the bot for a person,
a team or a group chat.

The package names the bot by the Microsoft App ID of its Azure Bot
registration, so register the bot first and pass that ID as --app-id. Teams
delivers messages to <public-url>/teams/messages, which must be reachable
over HTTPS. The steps that remain in Azure and in Teams are printed to stderr.`,
		RunE: func(*cobra.Command, []string) error {
			if appID == "" {
				return usage("--app-id is required: the Microsoft App ID of the Azure Bot registration")
			}
			if publicURL == "" {
				return usage("--public-url is required: Teams calls kōjō at <public-url>%s", teams.MessagesPath)
			}
			pkg, err := teams.Package(appID, publicURL, opts)
			if err != nil {
				return usage("%v", err)
			}
			if outFile == "-" {
				_, _ = g.out.Write(pkg)
			} else {
				if err := os.WriteFile(outFile, pkg, 0o644); err != nil {
					return failed("%v", err)
				}
				g.eprintf("wrote %s\n", outFile)
			}

			tenant := tenantID
			if tenant == "" {
				tenant = "${TEAMS_TENANT_ID}"
			}
			endpoint := strings.TrimRight(publicURL, "/") + teams.MessagesPath
			g.eprintf(`
1. In the Azure portal, open the Azure Bot resource with app ID %s
   (or create one: Create a resource → Azure Bot, type of app Single Tenant).
   - Configuration → Messaging endpoint: %s
   - Configuration → Manage, next to Microsoft App ID → New client secret.
     Copy its value.
   - Channels → Microsoft Teams → agree to the terms and apply.
2. Add to kojo.yaml, and put the secret in the environment kōjō reads:

  chat:
    teams:
      app_id: %s
      app_password: ${TEAMS_APP_PASSWORD}
      tenant_id: %s      # the bot's App Tenant ID

3. Run kojo doctor: "chat teams" gets a token with these credentials.
4. Install the package in Teams. For yourself or one team: Apps → Manage your
   apps → Upload an app → Upload a custom app. For the whole organization: the
   Teams admin center → Teams apps → Manage apps → Upload new app.
5. Give the people who may trigger changes and decide approvals the operator
   role in the dashboard (Settings → Access). kōjō matches a Teams user to a
   kōjō user by email address.
`, strings.ToLower(appID), endpoint, strings.ToLower(appID), tenant)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&appID, "app-id", "", "the Microsoft App ID of the Azure Bot registration")
	f.StringVar(&publicURL, "public-url", "", "kōjō's public URL (server.public_url), where Teams sends messages")
	f.StringVar(&tenantID, "tenant-id", "", "the bot's tenant ID, for the kojo.yaml block that is printed")
	f.StringVarP(&outFile, "output", "o", "kojo-teams.zip", "write the package to this file (- for stdout)")
	f.StringVar(&opts.Name, "name", "", "the bot's name in Teams, at most 30 characters (default kōjō)")
	f.StringVar(&opts.Version, "app-version", "", "the app's version; raise it to update an installed app (default 1.0.0)")
	f.StringVar(&opts.Developer, "developer", "", "the organization shown as the app's developer (default kōjō)")
	f.StringVar(&opts.PrivacyURL, "privacy-url", "", "privacy statement shown on the app's page (default: the public URL)")
	f.StringVar(&opts.TermsURL, "terms-url", "", "terms of use shown on the app's page (default: the public URL)")
	return cmd
}
