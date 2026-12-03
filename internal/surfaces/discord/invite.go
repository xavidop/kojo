package discord

import (
	"fmt"
	"net/url"
	"strconv"
)

// Permissions the bot needs in the channels it is used in
// (https://discord.com/developers/docs/topics/permissions).
const (
	permViewChannel           = 1 << 10 // receive the messages that mention it
	permSendMessages          = 1 << 11
	permReadMessageHistory    = 1 << 16 // a reply needs it
	permSendMessagesInThreads = 1 << 38

	// Permissions is the permission set of the invite URL.
	Permissions = permViewChannel | permSendMessages | permReadMessageHistory | permSendMessagesInThreads
)

// authorizeURL is where a server's manager adds an application to a server.
const authorizeURL = "https://discord.com/oauth2/authorize"

// InviteURL is the URL that adds the bot to a server: the bot scope, with
// the permissions kōjō needs. When guildID is set the server is preselected
// and cannot be changed on Discord's page.
func InviteURL(applicationID, guildID string) (string, error) {
	if !isSnowflake(applicationID) {
		return "", fmt.Errorf("discord: %q is not an application ID (it is a number, shown on the application's General Information page)", applicationID)
	}
	q := url.Values{
		"client_id":   {applicationID},
		"scope":       {"bot"},
		"permissions": {strconv.FormatInt(Permissions, 10)},
	}
	if guildID != "" {
		if !isSnowflake(guildID) {
			return "", fmt.Errorf("discord: %q is not a server ID", guildID)
		}
		q.Set("guild_id", guildID)
		q.Set("disable_guild_select", "true")
	}
	return authorizeURL + "?" + q.Encode(), nil
}
