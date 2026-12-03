package slack

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"go.yaml.in/yaml/v3"
)

// BotScopes are the OAuth scopes the bot token needs:
//
//   - app_mentions:read: receive messages that mention the bot
//   - chat:write: post and update messages
//   - im:history: receive direct messages
//   - im:read, im:write: see and open direct message conversations
//   - users:read, users:read.email: resolve a sender's name and email, which
//     maps the sender onto a kōjō user
var BotScopes = []string{
	"app_mentions:read",
	"chat:write",
	"im:history",
	"im:read",
	"im:write",
	"users:read",
	"users:read.email",
}

// BotEvents are the Events API subscriptions of the bot.
var BotEvents = []string{"app_mention", "message.im"}

// manifestHeader is written above the YAML; Slack ignores comments.
const manifestHeader = `# Slack app manifest for kōjō (%s mode).
# Create the app at https://api.slack.com/apps?new_app=1 with "From a manifest".
`

type manifest struct {
	Display  manifestDisplay  `yaml:"display_information"`
	Features manifestFeatures `yaml:"features"`
	OAuth    manifestOAuth    `yaml:"oauth_config"`
	Settings manifestSettings `yaml:"settings"`
}

type manifestDisplay struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

type manifestFeatures struct {
	AppHome manifestAppHome `yaml:"app_home"`
	BotUser manifestBotUser `yaml:"bot_user"`
}

type manifestAppHome struct {
	HomeTab          bool `yaml:"home_tab_enabled"`
	MessagesTab      bool `yaml:"messages_tab_enabled"`
	MessagesReadOnly bool `yaml:"messages_tab_read_only_enabled"`
}

type manifestBotUser struct {
	DisplayName  string `yaml:"display_name"`
	AlwaysOnline bool   `yaml:"always_online"`
}

type manifestOAuth struct {
	Scopes manifestScopes `yaml:"scopes"`
}

type manifestScopes struct {
	Bot []string `yaml:"bot"`
}

type manifestSettings struct {
	Events        manifestEvents        `yaml:"event_subscriptions"`
	Interactivity manifestInteractivity `yaml:"interactivity"`
	OrgDeploy     bool                  `yaml:"org_deploy_enabled"`
	SocketMode    bool                  `yaml:"socket_mode_enabled"`
	TokenRotation bool                  `yaml:"token_rotation_enabled"`
}

type manifestEvents struct {
	RequestURL string   `yaml:"request_url,omitempty"`
	BotEvents  []string `yaml:"bot_events"`
}

type manifestInteractivity struct {
	Enabled    bool   `yaml:"is_enabled"`
	RequestURL string `yaml:"request_url,omitempty"`
}

// Manifest returns the Slack app manifest, as YAML, for kojo setup slack:
// the bot scopes and event subscriptions the adapter needs, interactivity
// for the approval buttons, and Socket Mode on or off.
//
// mode is socket (the default when empty) or http. In http mode the request
// URLs are publicURL + /slack/events and /slack/interactive, and publicURL
// must be an https URL, which is all Slack accepts. In socket mode publicURL
// is not used.
func Manifest(publicURL, mode string) ([]byte, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = ModeSocket
	}

	m := manifest{
		Display: manifestDisplay{
			Name:        "kojo",
			Description: "kōjō, the self-hosted software factory",
		},
		Features: manifestFeatures{
			// The messages tab is what lets people DM the bot.
			AppHome: manifestAppHome{MessagesTab: true},
			BotUser: manifestBotUser{DisplayName: "kojo", AlwaysOnline: true},
		},
		OAuth: manifestOAuth{Scopes: manifestScopes{Bot: BotScopes}},
		Settings: manifestSettings{
			Events:        manifestEvents{BotEvents: BotEvents},
			Interactivity: manifestInteractivity{Enabled: true},
		},
	}

	switch mode {
	case ModeSocket:
		m.Settings.SocketMode = true
	case ModeHTTP:
		base, err := requestBase(publicURL)
		if err != nil {
			return nil, err
		}
		m.Settings.Events.RequestURL = base + EventsPath
		m.Settings.Interactivity.RequestURL = base + InteractivePath
	default:
		return nil, fmt.Errorf("slack: unknown mode %q (want %s or %s)", mode, ModeSocket, ModeHTTP)
	}

	body, err := yaml.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("slack: encode the manifest: %w", err)
	}
	return append([]byte(fmt.Sprintf(manifestHeader, mode)), body...), nil
}

// requestBase validates the public URL Slack will call and returns it
// without a trailing slash.
func requestBase(publicURL string) (string, error) {
	if strings.TrimSpace(publicURL) == "" {
		return "", errors.New("slack: http mode needs the public URL of kōjō")
	}
	u, err := url.Parse(strings.TrimSpace(publicURL))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("slack: %q is not a URL", publicURL)
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("slack: the public URL must be https for Slack to call it, got %q", publicURL)
	}
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimRight(u.String(), "/"), nil
}
