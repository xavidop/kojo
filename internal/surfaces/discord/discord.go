// Package discord is the Discord chat adapter: mentions and direct messages
// in, replies and approval buttons out.
//
// It holds one gateway connection, which kōjō opens, so it needs no public
// ingress: messages and button clicks both arrive as gateway events. The
// connection identifies with the GUILD_MESSAGES and DIRECT_MESSAGES intents
// only. Without the privileged message-content intent Discord still delivers
// the content of direct messages and of messages that mention the bot, which
// are the only ones the adapter takes.
//
// Discord gives a bot no email address, so who may do what is decided from
// the sender's roles in one server (chat.discord.guild_id): chat.discord.roles
// maps Discord role IDs to kōjō roles. Messages from other servers are
// ignored, and a direct message is only taken from a member of that server.
//
// Delivery is at most once per event: the gateway does not redeliver an event
// the adapter received, so a message the Handler refuses is answered with a
// short notice instead of being retried. Events replayed after a resume are
// de-duplicated.
package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// Surface is the adapter's name, as it appears in chat.Thread.Surface.
	Surface = "discord"

	// defaultAPIURL is Discord's HTTP API, without the version.
	defaultAPIURL = "https://discord.com/api"
	// apiVersion is the version of the HTTP API and of the gateway.
	apiVersion = "10"

	// UserChannelPrefix starts a chat.Thread.Channel that names a person
	// instead of a channel: "user:<user id>" posts to that user's direct
	// messages. A channel ID and a user ID look the same in Discord, so the
	// prefix is what tells them apart.
	UserChannelPrefix = "user:"
)

// Gateway intents (https://discord.com/developers/docs/events/gateway#gateway-intents).
const (
	intentGuildMessages  = 1 << 9
	intentDirectMessages = 1 << 12

	// Intents is what the adapter identifies with: messages in servers and
	// direct messages. Neither is privileged. Interactions (button clicks)
	// need no intent.
	Intents = intentGuildMessages | intentDirectMessages
)

const (
	// workTimeout bounds the handling of one event, lookups included.
	workTimeout = 30 * time.Second
	// httpTimeout bounds one Discord API call of the default HTTP client.
	httpTimeout = 30 * time.Second

	seenLimit   = 4096 // message and interaction IDs remembered for de-duplication
	seenTTL     = time.Hour
	memberLimit = 2048 // members looked up for direct messages
	// memberTTL is how long a member's roles are trusted for direct
	// messages. It is short because it is also how long a removed role
	// keeps working there.
	memberTTL = time.Minute
	dmLimit   = 2048 // user ID → DM channel ID
	// rootLimit and rootTTL bound the replies remembered with the message
	// their conversation started from (Adapter.roots).
	rootLimit = 4096
	rootTTL   = 24 * time.Hour
)

// Adapter is the Discord implementation of chat.Adapter.
type Adapter struct {
	cfg  config.Discord
	log  *slog.Logger
	rest *restClient
	now  func() time.Time

	gw gatewayTuning

	seen    *lru[string, struct{}]
	members *lru[string, lookedUp]
	dms     *lru[string, string]
	// roots maps a reply, the bot's or a person's, to the message its
	// conversation started from: Discord has no threads, and a person
	// answering kōjō replies to kōjō's message, not to the first one.
	roots *lru[string, string]

	identMu sync.Mutex
	ident   identity

	work sync.WaitGroup // events being handled
}

// identity is who the bot token belongs to.
type identity struct {
	userID   string
	username string
}

var _ chat.Adapter = (*Adapter)(nil)

type options struct {
	log    *slog.Logger
	client *http.Client
}

// Option configures New.
type Option func(*options)

// WithLogger sets the logger. The default is slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.log = l
		}
	}
}

// WithHTTPClient sets the HTTP client used for Discord API calls. The
// default is a client with a 30 second timeout.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) {
		if c != nil {
			o.client = c
		}
	}
}

// New builds the adapter from the Discord section of kojo.yaml. It fails
// when the token or the server is missing or a role mapping names something
// that is not a kōjō role; it makes no network call (Check does).
func New(cfg config.Discord, opts ...Option) (*Adapter, error) {
	o := options{log: slog.Default(), client: &http.Client{Timeout: httpTimeout}}
	for _, opt := range opts {
		opt(&o)
	}

	cfg.BotToken = strings.TrimSpace(cfg.BotToken)
	// The developer portal shows the bare token; "Bot " is how it travels.
	cfg.BotToken = strings.TrimSpace(strings.TrimPrefix(cfg.BotToken, "Bot "))
	if cfg.BotToken == "" {
		return nil, errors.New("discord: bot_token is required")
	}
	if cfg.GuildID == "" {
		return nil, errors.New("discord: guild_id is required")
	}
	for id, role := range cfg.Roles {
		if !validRole(role) {
			return nil, fmt.Errorf("discord: roles: %q (role %s) is not a kōjō role (want one of %s)",
				role, id, strings.Join(config.Roles, ", "))
		}
	}

	base := strings.TrimRight(cfg.APIURL, "/")
	if base == "" {
		base = defaultAPIURL
	}
	return &Adapter{
		cfg:     cfg,
		log:     o.log,
		rest:    newRESTClient(base+"/v"+apiVersion, cfg.BotToken, o.client, o.log),
		now:     time.Now,
		gw:      defaultGatewayTuning(),
		seen:    newLRU[string, struct{}](seenLimit, seenTTL, time.Now),
		members: newLRU[string, lookedUp](memberLimit, memberTTL, time.Now),
		dms:     newLRU[string, string](dmLimit, 0, time.Now),
		roots:   newLRU[string, string](rootLimit, rootTTL, time.Now),
	}, nil
}

// Name is the surface name: discord.
func (a *Adapter) Name() string { return Surface }

// Routes returns nothing: messages and button clicks come over the gateway
// connection Run holds.
func (a *Adapter) Routes(chat.Handler) map[string]http.Handler { return nil }

// Check verifies the configuration against Discord. It is what kojo doctor
// runs. It checks that the token is a bot's, that it belongs to
// application_id when one is configured, that the bot is a member of the
// server, and that every role ID of the role mapping exists there. The bot's
// identity is logged.
func (a *Adapter) Check(ctx context.Context) error {
	me, err := a.rest.currentUser(ctx)
	if err != nil {
		if isStatus(err, http.StatusUnauthorized) {
			return errors.New("discord: Discord refused bot_token (reset the token in the developer portal, Bot page)")
		}
		return fmt.Errorf("discord: get the bot's user: %w", err)
	}
	if !me.Bot {
		return errors.New("discord: bot_token does not belong to a bot user")
	}
	a.setIdentity(identity{userID: me.ID, username: me.Username})

	if want := a.cfg.ApplicationID; want != "" {
		app, err := a.rest.currentApplication(ctx)
		if err != nil {
			return fmt.Errorf("discord: get the bot's application: %w", err)
		}
		if app.ID != want {
			return fmt.Errorf("discord: bot_token belongs to application %s, not to application_id %s", app.ID, want)
		}
	}

	g, err := a.rest.guild(ctx, a.cfg.GuildID)
	if err != nil {
		if isStatus(err, http.StatusForbidden) || isStatus(err, http.StatusNotFound) {
			return fmt.Errorf("discord: the bot is not a member of server %s (guild_id): invite it with the URL kojo setup discord prints", a.cfg.GuildID)
		}
		return fmt.Errorf("discord: get server %s: %w", a.cfg.GuildID, err)
	}
	known := make(map[string]bool, len(g.Roles))
	for _, r := range g.Roles {
		known[r.ID] = true
	}
	known[g.ID] = true // @everyone has the server's ID
	var missing []string
	for _, id := range sortedKeys(a.cfg.Roles) {
		if !known[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("discord: roles: server %q has no role with ID %s", g.Name, strings.Join(missing, ", "))
	}

	a.log.Info("discord: the bot token works", "bot", me.Username, "bot_id", me.ID, "server", g.Name, "server_id", g.ID)
	return nil
}

// self returns the bot's own user ID. It is known once Check has run or the
// gateway has sent Ready, which is before any event is handled.
func (a *Adapter) self() identity {
	a.identMu.Lock()
	defer a.identMu.Unlock()
	return a.ident
}

func (a *Adapter) setIdentity(id identity) {
	if id.userID == "" {
		return
	}
	a.identMu.Lock()
	defer a.identMu.Unlock()
	a.ident = id
}

func validRole(role string) bool { return slices.Contains(config.Roles, role) }

func sortedKeys(m map[string]string) []string { return slices.Sorted(maps.Keys(m)) }
