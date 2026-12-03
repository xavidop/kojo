package slack

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// manifestDoc reads back what Slack reads from the manifest.
type manifestDoc struct {
	Display struct {
		Name string `yaml:"name"`
	} `yaml:"display_information"`
	Features struct {
		AppHome struct {
			MessagesTab bool `yaml:"messages_tab_enabled"`
			ReadOnly    bool `yaml:"messages_tab_read_only_enabled"`
		} `yaml:"app_home"`
		BotUser struct {
			DisplayName string `yaml:"display_name"`
		} `yaml:"bot_user"`
	} `yaml:"features"`
	OAuth struct {
		Scopes struct {
			Bot []string `yaml:"bot"`
		} `yaml:"scopes"`
	} `yaml:"oauth_config"`
	Settings struct {
		Events struct {
			RequestURL *string  `yaml:"request_url"`
			BotEvents  []string `yaml:"bot_events"`
		} `yaml:"event_subscriptions"`
		Interactivity struct {
			Enabled    bool    `yaml:"is_enabled"`
			RequestURL *string `yaml:"request_url"`
		} `yaml:"interactivity"`
		SocketMode bool `yaml:"socket_mode_enabled"`
	} `yaml:"settings"`
}

func parseManifest(t *testing.T, publicURL, mode string) manifestDoc {
	t.Helper()
	raw, err := Manifest(publicURL, mode)
	require.NoError(t, err)
	var doc manifestDoc
	require.NoError(t, yaml.Unmarshal(raw, &doc), string(raw))
	return doc
}

func TestManifestSocketMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"socket", "", " Socket "} {
		doc := parseManifest(t, "https://kojo.example.com", mode)

		assert.Equal(t, "kojo", doc.Display.Name)
		assert.Equal(t, "kojo", doc.Features.BotUser.DisplayName)
		assert.True(t, doc.Features.AppHome.MessagesTab, "people must be able to DM the bot")
		assert.False(t, doc.Features.AppHome.ReadOnly)
		assert.Equal(t, []string{
			"app_mentions:read", "chat:write", "im:history", "im:read", "im:write", "users:read", "users:read.email",
		}, doc.OAuth.Scopes.Bot)
		assert.Equal(t, []string{"app_mention", "message.im"}, doc.Settings.Events.BotEvents)
		assert.True(t, doc.Settings.Interactivity.Enabled)
		assert.True(t, doc.Settings.SocketMode)
		assert.Nil(t, doc.Settings.Events.RequestURL, "socket mode has no request URLs")
		assert.Nil(t, doc.Settings.Interactivity.RequestURL)
	}

	// The public URL is not needed in socket mode.
	doc := parseManifest(t, "", "socket")
	assert.True(t, doc.Settings.SocketMode)
}

func TestManifestHTTPMode(t *testing.T) {
	t.Parallel()
	for _, publicURL := range []string{"https://kojo.example.com", "https://kojo.example.com/", " https://kojo.example.com "} {
		doc := parseManifest(t, publicURL, "http")

		assert.False(t, doc.Settings.SocketMode)
		require.NotNil(t, doc.Settings.Events.RequestURL)
		assert.Equal(t, "https://kojo.example.com/slack/events", *doc.Settings.Events.RequestURL)
		require.NotNil(t, doc.Settings.Interactivity.RequestURL)
		assert.Equal(t, "https://kojo.example.com/slack/interactive", *doc.Settings.Interactivity.RequestURL)
		assert.True(t, doc.Settings.Interactivity.Enabled)
		assert.Equal(t, BotScopes, doc.OAuth.Scopes.Bot)
		assert.Equal(t, BotEvents, doc.Settings.Events.BotEvents)
	}

	// kōjō served under a path prefix.
	doc := parseManifest(t, "https://tools.example.com/kojo/", "http")
	assert.Equal(t, "https://tools.example.com/kojo/slack/events", *doc.Settings.Events.RequestURL)
}

func TestManifestErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		publicURL string
		mode      string
		want      string
	}{
		{name: "http mode without a URL", mode: "http", want: "needs the public URL"},
		{name: "http mode with a plain http URL", publicURL: "http://localhost:8080", mode: "http", want: "must be https"},
		{name: "http mode with something that is no URL", publicURL: "kojo.example.com", mode: "http", want: "not a URL"},
		{name: "unknown mode", publicURL: "https://kojo.example.com", mode: "rtm", want: "unknown mode"},
	}
	for _, tt := range tests {
		_, err := Manifest(tt.publicURL, tt.mode)
		require.ErrorContains(t, err, tt.want, tt.name)
	}
}
