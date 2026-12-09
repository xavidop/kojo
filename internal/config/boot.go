// Package config holds kōjō's two kinds of configuration.
//
// Boot (this file) is the deployment config, kojo.yaml: what the process
// needs to start (database, public URL, secrets, sandbox driver). It changes
// with a redeploy.
//
// Runtime (runtime.go) is the runtime config: skills, repos, schedules, model
// tiers, budgets, merge policy and RBAC. It lives in Postgres as versioned
// revisions, is edited from the dashboard and hot-reloaded.
package config

import (
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Boot is kojo.yaml.
type Boot struct {
	// Dev turns on development mode: it allows the insecure sandbox drivers
	// (docker, fake), runc on Kubernetes and a dashboard without OIDC. kojo
	// doctor fails a production check while it is set.
	Dev      bool     `yaml:"dev,omitempty" json:"dev,omitempty"`
	Server   Server   `yaml:"server" json:"server"`
	Database Database `yaml:"database" json:"database"`
	Forges   Forges   `yaml:"forges,omitempty" json:"forges,omitempty"`
	Chat     Chat     `yaml:"chat,omitempty" json:"chat,omitempty"`
	// Trackers are the issue trackers kōjō takes work from: Linear, Jira
	// Cloud and Asana.
	Trackers Trackers `yaml:"trackers,omitempty" json:"trackers,omitempty"`
	// Alerts are the sources of production alerts kōjō takes work from:
	// Sentry and Datadog Error Tracking.
	Alerts Alerts `yaml:"alerts,omitempty" json:"alerts,omitempty"`
	// Secrets is the key kōjō seals stored secrets with: the tokens an
	// OAuth sign-in to an MCP server gives. Only that sign-in needs it.
	Secrets Secrets `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	// Credentials are named secrets, or ways to get one, for kits, agent
	// engines, plugins and MCP servers to name. A credential's type says
	// which of them may: a header credential goes to any of them and a
	// basic one to all but an engine, and kojo-proxy sets those on a
	// sandbox's requests, where the sandbox sees a placeholder; the other
	// types are for url MCP servers, which kōjō dials from its own process.
	// A name may not be a configured forge's.
	Credentials map[string]NamedCredential `yaml:"credentials,omitempty" json:"credentials,omitempty"`
	// MCP is what the deployment allows MCP servers to reach.
	MCP     MCPBoot `yaml:"mcp,omitempty" json:"mcp,omitempty"`
	Models  Models  `yaml:"models" json:"models"`
	Sandbox Sandbox `yaml:"sandbox" json:"sandbox"`
	// Defaults are initial values only: after install they are managed in
	// the dashboard and stored as config revisions.
	Defaults Defaults `yaml:"defaults,omitempty" json:"defaults,omitempty"`
	// Seed is only read on the first start against an empty database.
	Seed      Seed      `yaml:"seed,omitempty" json:"seed,omitempty"`
	Telemetry Telemetry `yaml:"telemetry,omitempty" json:"telemetry,omitempty"`
}

// Server is the HTTP server: dashboard, API, webhooks and MCP.
type Server struct {
	// PublicURL is how forges, Slack and browsers reach kōjō.
	PublicURL string `yaml:"public_url" json:"public_url"`
	// Listen is the address to bind. Default ":8080".
	Listen string `yaml:"listen,omitempty" json:"listen,omitempty"`
	// MetricsListen is the address /metrics is served on, apart from the
	// dashboard, the API and the webhooks, so that putting Listen on a
	// public network does not publish the metrics. "off" serves none.
	// Default "127.0.0.1:9090"; the Helm chart sets ":9090".
	MetricsListen string `yaml:"metrics_listen,omitempty" json:"metrics_listen,omitempty"`
	Auth          Auth   `yaml:"auth,omitempty" json:"auth,omitempty"`
	// Workers is how many sessions this replica runs at once. Default 4.
	Workers int `yaml:"workers,omitempty" json:"workers,omitempty"`
	// NetworkPolicy says whether NetworkPolicies limit who reaches Postgres,
	// kojo-proxy's admin port and the metrics port. The Helm chart sets it
	// from networkPolicy.enabled, and `kojo doctor` warns when it is false.
	// Unset, kōjō does not know and doctor does not check.
	NetworkPolicy *bool `yaml:"network_policy,omitempty" json:"network_policy,omitempty"`
}

// Auth configures who may use the dashboard and the API.
type Auth struct {
	OIDC *OIDC `yaml:"oidc,omitempty" json:"oidc,omitempty"`
	// Tokens are static API tokens for the CLI, CI and MCP clients.
	Tokens []APIToken `yaml:"tokens,omitempty" json:"tokens,omitempty"`
	// Admins are the emails written to the rbac object with the admin role
	// on the first start against an empty database. After that, roles are
	// managed in the dashboard and a change here has no effect.
	Admins []string `yaml:"admins,omitempty" json:"admins,omitempty"`
	// SessionSecret signs the dashboard's session cookie. When empty a
	// random one is generated at start, which signs everyone out on restart
	// and does not work with more than one replica.
	SessionSecret string `yaml:"session_secret,omitempty" json:"session_secret,omitempty"`
}

// OIDC is the identity provider of the dashboard.
type OIDC struct {
	Issuer       string   `yaml:"issuer" json:"issuer"`
	ClientID     string   `yaml:"client_id" json:"client_id"`
	ClientSecret string   `yaml:"client_secret,omitempty" json:"client_secret,omitempty"`
	Scopes       []string `yaml:"scopes,omitempty" json:"scopes,omitempty"`
	// AllowedDomains restricts sign-in to these email domains.
	AllowedDomains []string `yaml:"allowed_domains,omitempty" json:"allowed_domains,omitempty"`
	// TrustUnverifiedEmail accepts an ID token that has no email_verified
	// claim, for identity providers that never send it (Microsoft Entra ID
	// and AD FS among them). Without it, such a token is refused: a
	// provider that does not vouch for an address may let a person pick
	// anyone's, an admin's included. Turn it on only for a provider whose
	// addresses your organization assigns. A token whose email_verified is
	// false is refused either way.
	TrustUnverifiedEmail bool `yaml:"trust_unverified_email,omitempty" json:"trust_unverified_email,omitempty"`
}

// APIToken is a static bearer token.
type APIToken struct {
	Name  string `yaml:"name" json:"name"`
	Token string `yaml:"token" json:"token"`
	// Role is viewer, skill:edit, operator or admin. Default operator.
	Role string `yaml:"role,omitempty" json:"role,omitempty"`
}

// Database is the Postgres connection. Postgres is the only hard dependency.
type Database struct {
	URL string `yaml:"url" json:"url"`
	// MaxConns is the size of the connection pool: 0 for pgx's default
	// (the larger of 4 and the number of CPUs), otherwise at least 3,
	// because the config watcher holds one connection for good, and a
	// lead, a campaign update or a login update holds one while it uses
	// another. Login updates (a sign-in's or a token refresh's, which may
	// wait on an authorization server) take at most half of the places left
	// after two, so with fewer than 6 connections one runs at a time per
	// replica. The default is 4 on a host with 4 CPUs or fewer, which is
	// that case.
	MaxConns int `yaml:"max_conns,omitempty" json:"max_conns,omitempty"`
}

// Forges are the code forges kōjō is connected to.
type Forges struct {
	GitHub    *GitHub    `yaml:"github,omitempty" json:"github,omitempty"`
	GitLab    *GitLab    `yaml:"gitlab,omitempty" json:"gitlab,omitempty"`
	Forgejo   *Forgejo   `yaml:"forgejo,omitempty" json:"forgejo,omitempty"`
	Bitbucket *Bitbucket `yaml:"bitbucket,omitempty" json:"bitbucket,omitempty"`
}

// GitHub is a GitHub App (github.com or Enterprise Server).
type GitHub struct {
	AppID string `yaml:"app_id" json:"app_id"`
	// PrivateKeyFile is the App's PEM private key. PrivateKey holds the PEM
	// itself instead (from an environment variable).
	PrivateKeyFile string `yaml:"private_key_file,omitempty" json:"private_key_file,omitempty"`
	PrivateKey     string `yaml:"private_key,omitempty" json:"private_key,omitempty"`
	WebhookSecret  string `yaml:"webhook_secret" json:"webhook_secret"`
	// BaseURL is the API root of a GitHub Enterprise Server
	// (https://ghe.example.com/api/v3). Empty means github.com.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
}

// GitLab is a GitLab instance reached with a project or group access token.
type GitLab struct {
	// BaseURL defaults to https://gitlab.com.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	Token   string `yaml:"token" json:"token"`
	// WebhookSecret is the webhook's secret token (X-Gitlab-Token).
	WebhookSecret string `yaml:"webhook_secret" json:"webhook_secret"`
}

// Forgejo is a Forgejo or Gitea instance reached with an access token.
type Forgejo struct {
	BaseURL       string `yaml:"base_url" json:"base_url"`
	Token         string `yaml:"token" json:"token"`
	WebhookSecret string `yaml:"webhook_secret" json:"webhook_secret"`
}

// Bitbucket is Bitbucket Cloud reached with an API token of the account
// kōjō acts as.
type Bitbucket struct {
	// Workspace is the workspace ID (slug) whose repositories kōjō lists.
	Workspace string `yaml:"workspace" json:"workspace"`
	// Token is an API token with scopes of the bot's Atlassian account.
	Token string `yaml:"token" json:"token"`
	// WebhookSecret is the secret of the repositories' webhooks
	// (X-Hub-Signature).
	WebhookSecret string `yaml:"webhook_secret" json:"webhook_secret"`
}

// Chat are the chat surfaces.
type Chat struct {
	Slack      *Slack      `yaml:"slack,omitempty" json:"slack,omitempty"`
	Teams      *Teams      `yaml:"teams,omitempty" json:"teams,omitempty"`
	Discord    *Discord    `yaml:"discord,omitempty" json:"discord,omitempty"`
	Mattermost *Mattermost `yaml:"mattermost,omitempty" json:"mattermost,omitempty"`
}

// Teams is the Microsoft Teams bot: an Azure Bot registration whose
// messaging endpoint is <public_url>/teams/messages.
type Teams struct {
	// AppID is the bot's Microsoft App ID (the application's client ID).
	AppID string `yaml:"app_id" json:"app_id"`
	// AppPassword is the application's client secret.
	AppPassword string `yaml:"app_password" json:"app_password"`
	// TenantID is the Microsoft Entra tenant of a single-tenant bot
	// registration (its App Tenant ID): the bot gets its token from this
	// tenant and serves only this tenant's users. Empty means a
	// multi-tenant registration, which needs allowed_tenants.
	TenantID string `yaml:"tenant_id,omitempty" json:"tenant_id,omitempty"`
	// AllowedTenants are further tenants whose users may talk to the bot.
	// A multi-tenant registration has no tenant_id and must list its
	// tenants here: anyone can install a multi-tenant bot, and kōjō trusts
	// the email a tenant reports for a user.
	AllowedTenants []string `yaml:"allowed_tenants,omitempty" json:"allowed_tenants,omitempty"`
	// TextFormat is how messages are sent: extendedmarkdown (default;
	// headings, lists, code blocks and tables) or markdown, Teams' older
	// format, in which kōjō sends tables as code blocks.
	TextFormat string `yaml:"text_format,omitempty" json:"text_format,omitempty"`
	// ServiceURL is the Bot Connector endpoint for messages that answer
	// no incoming one, such as a schedule's notify. Default
	// https://smba.trafficmanager.net/teams/ (the public cloud). kōjō
	// sends the bot's token only to the Teams endpoints it knows and to
	// this host.
	ServiceURL string `yaml:"service_url,omitempty" json:"service_url,omitempty"`
	// LoginURL overrides https://login.microsoftonline.com, where the bot
	// gets its access token (sovereign clouds, a mock in tests).
	LoginURL string `yaml:"login_url,omitempty" json:"login_url,omitempty"`
	// TokenScope overrides https://api.botframework.com/.default.
	TokenScope string `yaml:"token_scope,omitempty" json:"token_scope,omitempty"`
	// OpenIDMetadataURL overrides
	// https://login.botframework.com/v1/.well-known/openidconfiguration,
	// the document that names the keys incoming requests are signed with.
	OpenIDMetadataURL string `yaml:"openid_metadata_url,omitempty" json:"openid_metadata_url,omitempty"`
}

// Discord is the Discord bot. It holds a gateway connection, so it needs no
// public ingress.
type Discord struct {
	// BotToken is the bot's token from the Discord developer portal.
	BotToken string `yaml:"bot_token" json:"bot_token"`
	// ApplicationID is the application the bot belongs to. When set, kojo
	// doctor checks that the token is that application's.
	ApplicationID string `yaml:"application_id,omitempty" json:"application_id,omitempty"`
	// GuildID is the ID of the server kōjō serves. Messages from other
	// servers are ignored, and a direct message is only taken from a
	// member of this server.
	GuildID string `yaml:"guild_id" json:"guild_id"`
	// Roles maps the ID of a role of that server to a kōjō role: viewer,
	// skill:edit, operator or admin. Discord gives a bot no email, so this
	// is how a sender gets a role; someone without a mapped role is
	// answered read-only. The server's own ID stands for @everyone.
	Roles map[string]string `yaml:"roles,omitempty" json:"roles,omitempty"`
	// Users maps a Discord user ID to the email of that person's entry in
	// the rbac object, for people whose roles are managed there. Those
	// roles add to the ones from Roles.
	Users map[string]string `yaml:"users,omitempty" json:"users,omitempty"`
	// APIURL overrides https://discord.com/api (a mock in tests).
	APIURL string `yaml:"api_url,omitempty" json:"api_url,omitempty"`
}

// Mattermost is a bot account on a Mattermost server. It holds a WebSocket
// connection to the server; button clicks come back to
// <public_url>/mattermost/actions.
type Mattermost struct {
	// URL is the server's base URL (https://chat.example.com).
	URL string `yaml:"url" json:"url"`
	// Token is the bot account's access token.
	Token string `yaml:"token" json:"token"`
	// ActionSecret signs the buttons kōjō posts, so a click can be told
	// from a forged request. Generated at start when empty, which does not
	// survive a restart or work with several replicas.
	ActionSecret string `yaml:"action_secret,omitempty" json:"action_secret,omitempty"`
}

// Slack is the Slack app.
type Slack struct {
	// Mode is socket (no public ingress needed) or http. Default socket.
	Mode     string `yaml:"mode,omitempty" json:"mode,omitempty"`
	BotToken string `yaml:"bot_token" json:"bot_token"`
	// AppToken is the app-level token (xapp-...) Socket Mode needs.
	AppToken string `yaml:"app_token,omitempty" json:"app_token,omitempty"`
	// SigningSecret verifies requests in http mode.
	SigningSecret string `yaml:"signing_secret,omitempty" json:"signing_secret,omitempty"`
	// APIURL overrides https://slack.com/api/ (the Slack mock in dev stacks).
	APIURL string `yaml:"api_url,omitempty" json:"api_url,omitempty"`
}

// Models is the model gateway.
type Models struct {
	// Gateway is "embedded" (Genkit runs in the kōjō process and calls the
	// providers directly) or the base URL of an OpenAI-compatible gateway
	// such as hikyaku (http://hikyaku:8080/v1).
	Gateway string `yaml:"gateway,omitempty" json:"gateway,omitempty"`
	// GatewayAPIKey authenticates to an external gateway.
	GatewayAPIKey string `yaml:"gateway_api_key,omitempty" json:"gateway_api_key,omitempty"`
	// Tiers map a tier name (fast, strong) to a model. Initial values only:
	// managed in the dashboard after install.
	Tiers map[string]Tier `yaml:"tiers" json:"tiers"`
	// Budgets are initial values only.
	Budgets Budgets `yaml:"budgets,omitempty" json:"budgets,omitempty"`
	// Embedder is the embedding model of team memory. Without one, memory
	// search falls back to Postgres full-text search.
	Embedder  *ModelRef `yaml:"embedder,omitempty" json:"embedder,omitempty"`
	Providers Providers `yaml:"providers,omitempty" json:"providers,omitempty"`
	// Recordings is the directory of recorded responses the mock provider
	// replays. KOJO_LIVE_MODELS=1 ignores it and calls the real providers.
	Recordings string `yaml:"recordings,omitempty" json:"recordings,omitempty"`
}

// ModelRef names a model on a provider.
type ModelRef struct {
	// Provider is anthropic, openai, googleai, vertexai, azure, bedrock,
	// openrouter, ollama or mock. Anything else (vLLM, LiteLLM) is reached
	// through the openai provider's base_url or an external gateway.
	Provider string `yaml:"provider" json:"provider"`
	// Model is the provider's model ID. With azure it is the name of a
	// deployment, not of a model.
	Model string `yaml:"model" json:"model"`
}

// Tier is one model tier.
type Tier struct {
	Provider string `yaml:"provider" json:"provider"`
	Model    string `yaml:"model" json:"model"`
	// Fallbacks are tried in order when the tier's model fails.
	Fallbacks []ModelRef `yaml:"fallbacks,omitempty" json:"fallbacks,omitempty"`
	// Price is what the model costs, in USD per million tokens. kōjō ships
	// no price table: without a price a tier's calls cost 0 and the USD
	// budgets cannot bound them (kojo doctor warns). The tier's fallbacks
	// are priced the same.
	Price *Price `yaml:"price,omitempty" json:"price,omitempty"`
	// RequestsPerMinute rate-limits the tier, per kōjō replica. Zero means
	// no limit.
	RequestsPerMinute int `yaml:"requests_per_minute,omitempty" json:"requests_per_minute,omitempty"`
}

// Price is what a model costs, in USD per million tokens.
type Price struct {
	InputPerMTok  float64 `yaml:"input_per_mtok" json:"input_per_mtok"`
	OutputPerMTok float64 `yaml:"output_per_mtok" json:"output_per_mtok"`
}

// Budgets are spend caps. A session that reaches its own cap stops and
// delivers what it has with a report. The daily cap counts every session of
// the install over the last 24 hours, evals included: once it is reached,
// sessions that have not started wait, and running ones stop at their next
// model call. The monthly cap works the same way over the calendar month.
type Budgets struct {
	PerSessionUSD float64 `yaml:"per_session_usd,omitempty" json:"per_session_usd,omitempty"`
	PerDayUSD     float64 `yaml:"per_day_usd,omitempty" json:"per_day_usd,omitempty"`
	// PerMonthUSD caps the whole install's spend since the first of the
	// calendar month, 00:00 UTC.
	PerMonthUSD float64 `yaml:"per_month_usd,omitempty" json:"per_month_usd,omitempty"`
}

// Providers hold per-provider settings. API keys are read from here or from
// the provider's usual environment variable (ANTHROPIC_API_KEY, ...).
type Providers struct {
	Anthropic ProviderKey `yaml:"anthropic,omitempty" json:"anthropic,omitempty"`
	OpenAI    OpenAI      `yaml:"openai,omitempty" json:"openai,omitempty"`
	// GoogleAI is Gemini through the Gemini API, with an API key.
	GoogleAI ProviderKey `yaml:"googleai,omitempty" json:"googleai,omitempty"`
	// VertexAI is Gemini through Google Cloud's Vertex AI, with Google
	// Cloud credentials.
	VertexAI VertexAI `yaml:"vertexai,omitempty" json:"vertexai,omitempty"`
	// Azure is Azure OpenAI or Microsoft Foundry.
	Azure Azure `yaml:"azure,omitempty" json:"azure,omitempty"`
	// Bedrock is Amazon Bedrock.
	Bedrock    Bedrock     `yaml:"bedrock,omitempty" json:"bedrock,omitempty"`
	OpenRouter ProviderKey `yaml:"openrouter,omitempty" json:"openrouter,omitempty"`
	Ollama     Ollama      `yaml:"ollama,omitempty" json:"ollama,omitempty"`
}

// ProviderKey is a provider that only needs an API key.
type ProviderKey struct {
	APIKey string `yaml:"api_key,omitempty" json:"api_key,omitempty"`
}

// VertexAI is Gemini on Vertex AI. It authenticates with Google's
// Application Default Credentials: the key file GOOGLE_APPLICATION_CREDENTIALS
// names, the gcloud login, or the metadata server (GKE Workload Identity, a
// VM's service account). The provider is loaded when a project and a
// location resolve.
type VertexAI struct {
	// Project is the Google Cloud project ID. Default GOOGLE_CLOUD_PROJECT.
	Project string `yaml:"project,omitempty" json:"project,omitempty"`
	// Location is a region (us-central1), a multi-region (us, eu) or global.
	// Default GOOGLE_CLOUD_LOCATION, then GOOGLE_CLOUD_REGION.
	Location string `yaml:"location,omitempty" json:"location,omitempty"`
	// BaseURL replaces the endpoint derived from the location, such as a
	// Private Service Connect endpoint. Requests keep the project and
	// location in their path.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
}

// Azure is Azure OpenAI or Microsoft Foundry, through their
// OpenAI-compatible v1 API (<endpoint>/openai/v1/). With an API key kōjō
// sends it in the api-key header; without one it signs in with Microsoft
// Entra ID (DefaultAzureCredential: a service principal in the environment,
// AKS workload identity, a managed identity, or an Azure CLI login). A
// tier's model is the name of a deployment. The provider is loaded when an
// endpoint resolves.
type Azure struct {
	// Endpoint is the resource's endpoint, such as
	// https://acme.openai.azure.com (Azure OpenAI) or
	// https://acme.services.ai.azure.com (Microsoft Foundry). Default
	// AZURE_OPENAI_ENDPOINT.
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	// APIKey is a key of the resource. Default AZURE_OPENAI_API_KEY.
	// Without one, kōjō uses Entra ID.
	APIKey string `yaml:"api_key,omitempty" json:"api_key,omitempty"`
}

// Bedrock is Amazon Bedrock, through its Converse API. Credentials come from
// the AWS SDK's default chain: environment variables, the shared config and
// credentials files, web identity (EKS IRSA), EKS Pod Identity and ECS task
// roles, and the EC2 instance role. There is no key in this file. The
// provider is loaded when a region resolves.
type Bedrock struct {
	// Region is the AWS region, such as us-east-1. Default AWS_REGION, then
	// AWS_DEFAULT_REGION.
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	// Profile names a profile of the shared AWS config files. Default
	// AWS_PROFILE, then the default profile.
	Profile string `yaml:"profile,omitempty" json:"profile,omitempty"`
	// Endpoint replaces the region's Bedrock Runtime endpoint, such as a VPC
	// interface endpoint.
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
}

// OpenAI is OpenAI or any OpenAI-compatible server (vLLM, LiteLLM).
type OpenAI struct {
	APIKey  string `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
}

// Ollama is a local Ollama server, for air-gapped installs.
type Ollama struct {
	// URL defaults to http://localhost:11434.
	URL string `yaml:"url,omitempty" json:"url,omitempty"`
}

// Sandbox selects and wires the sandbox driver.
type Sandbox struct {
	// Driver is sbx, k8s or e2b. docker and fake exist for development and
	// need dev: true.
	Driver string        `yaml:"driver" json:"driver"`
	SBX    SBXDriver     `yaml:"sbx,omitempty" json:"sbx,omitempty"`
	K8s    K8sDriver     `yaml:"k8s,omitempty" json:"k8s,omitempty"`
	E2B    E2BDriver     `yaml:"e2b,omitempty" json:"e2b,omitempty"`
	Docker DockerDriver  `yaml:"docker,omitempty" json:"docker,omitempty"`
	Proxy  ProxySettings `yaml:"proxy,omitempty" json:"proxy,omitempty"`
	// TTL is how long a sandbox may live. Default 4h. A question to open a
	// pull request (merge policy ask) closes no later than 30 minutes
	// before the sandbox that holds the change expires; without an answer
	// the change becomes a draft.
	TTL Duration `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	// Image is the sandbox image of kits that name none. Default: the
	// kojo-toolchain image of this release.
	Image string `yaml:"image,omitempty" json:"image,omitempty"`
	// MaxResources is the most CPU, memory and disk any kit gets, in
	// Kubernetes quantity syntax ({cpu: "2", memory: 4Gi, disk: 20Gi}). A
	// kit that asks for more gets this much instead, and the driver logs
	// it; a kit that asks for less, or names no quantity, is unchanged.
	// It fits kits to smaller machines: the built-in kits ask for up to 8
	// CPUs and 16Gi. Empty: no cap. The docker driver also lowers a request
	// to what the Docker daemon has; the e2b driver sends no kit resources.
	MaxResources sandbox.Resources `yaml:"max_resources,omitempty" json:"max_resources,omitempty"`
}

// SBXDriver is Docker Sandboxes: one microVM per session.
type SBXDriver struct {
	// Binary is the sbx CLI. Default "sbx" on PATH.
	Binary string `yaml:"binary,omitempty" json:"binary,omitempty"`
	// KitsDir is where kōjō writes the kit it generates per skill.
	KitsDir string `yaml:"kits_dir,omitempty" json:"kits_dir,omitempty"`
}

// K8sDriver is Kubernetes Agent Sandbox.
type K8sDriver struct {
	// Namespace sandboxes run in. Default: kōjō's own namespace.
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	// RuntimeClass is kata, gvisor, or a cluster-specific name.
	RuntimeClass string `yaml:"runtime_class,omitempty" json:"runtime_class,omitempty"`
	// WarmPoolSize is the number of pre-warmed pods per template.
	WarmPoolSize int `yaml:"warm_pool_size,omitempty" json:"warm_pool_size,omitempty"`
	// ProxyImage records the image of kojo-proxy. The binary does not read
	// it: the Helm chart deploys the proxy and writes its image here so the
	// rendered config says what runs.
	ProxyImage string `yaml:"proxy_image,omitempty" json:"proxy_image,omitempty"`
	// Kubeconfig is used outside a cluster. Empty means in-cluster config.
	Kubeconfig   string `yaml:"kubeconfig,omitempty" json:"kubeconfig,omitempty"`
	StorageClass string `yaml:"storage_class,omitempty" json:"storage_class,omitempty"`
	// UnschedulableTimeout is how long a sandbox pod may stay unschedulable
	// (no node has room for its requests) before creating the sandbox fails
	// with the scheduler's reason. It is the time a cluster autoscaler gets
	// to add a node. Default 2m. Starting a sandbox has 5 minutes in all, so
	// a longer value waits at most that long.
	UnschedulableTimeout Duration `yaml:"unschedulable_timeout,omitempty" json:"unschedulable_timeout,omitempty"`
}

// E2BDriver runs sandboxes on an E2B-compatible service: E2B Cloud, a
// self-hosted E2B, or CubeSandbox. Each sandbox is a microVM the service
// runs; kōjō reaches it over the service's API. The service's sandboxes must
// be able to connect to kojo-proxy (sandbox.proxy.advertise_url): it is the
// only destination they are allowed.
type E2BDriver struct {
	// APIKey authenticates to the service.
	APIKey string `yaml:"api_key" json:"api_key"`
	// APIURL is the service's control API. Default https://api.<domain>.
	APIURL string `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	// Domain is where sandboxes are reachable (<port>-<id>.<domain>).
	// Default e2b.app.
	Domain string `yaml:"domain,omitempty" json:"domain,omitempty"`
	// SandboxURL is one fixed URL for every sandbox, for a service whose
	// sandbox proxy routes by header instead of by host name (CubeSandbox
	// without a wildcard domain). Default: https://<port>-<id>.<domain>.
	SandboxURL string `yaml:"sandbox_url,omitempty" json:"sandbox_url,omitempty"`
	// Template is the sandbox template used when a skill's kit names no
	// image and sandbox.image is not set. On this driver a kit's image is a
	// template name or ID.
	Template string `yaml:"template,omitempty" json:"template,omitempty"`
}

// DockerDriver runs sandboxes as plain containers. Development only.
type DockerDriver struct {
	// Binary is the docker CLI. Default "docker" on PATH.
	Binary string `yaml:"binary,omitempty" json:"binary,omitempty"`
	// Network is the Docker network sandboxes join. kōjō creates an internal
	// one (no route out except the proxy) when empty.
	Network string `yaml:"network,omitempty" json:"network,omitempty"`
}

// ProxySettings configure kojo-proxy.
type ProxySettings struct {
	// Mode is embedded (the proxy runs in the kōjō process) or remote (a
	// separate `kojo proxy` deployment). Default: embedded, and remote for
	// the k8s driver.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Listen is the address sandboxes connect to. Default ":3128".
	Listen string `yaml:"listen,omitempty" json:"listen,omitempty"`
	// AdvertiseURL is the proxy's address as sandboxes see it
	// (http://kojo-proxy.kojo.svc:3128).
	AdvertiseURL string `yaml:"advertise_url,omitempty" json:"advertise_url,omitempty"`
	// AdminURL is the remote proxy's admin API (http://kojo-proxy:3129). It
	// is one replica, unless admin_discovery is dns.
	AdminURL string `yaml:"admin_url,omitempty" json:"admin_url,omitempty"`
	// AdminDiscovery is how kōjō finds the proxy's replicas. Empty: one
	// replica at admin_url, or the replicas of admin_urls. dns: every
	// address the host of admin_url resolves to is a replica, resolved again
	// every 5 seconds; on Kubernetes, a headless Service that publishes
	// replicas before they are ready, as the Helm chart's proxy-admin
	// Service does. Several replicas need ca_cert_file and ca_key_file.
	AdminDiscovery string `yaml:"admin_discovery,omitempty" json:"admin_discovery,omitempty"`
	// AdminURLs are the admin APIs of several replicas, instead of
	// admin_url, for replicas at fixed addresses.
	AdminURLs []string `yaml:"admin_urls,omitempty" json:"admin_urls,omitempty"`
	// SyncTimeout is how long a `kojo proxy` replica waits, after it
	// starts, for a kōjō server to send it the sandbox policies before it
	// reports ready on /readyz anyway. Until a kōjō server has synced it, a
	// replica is not ready and takes no sandbox traffic. Default 30s.
	SyncTimeout Duration `yaml:"sync_timeout,omitempty" json:"sync_timeout,omitempty"`
	// AdminListen is the address of the admin API in `kojo proxy`.
	// Default ":3129".
	AdminListen string `yaml:"admin_listen,omitempty" json:"admin_listen,omitempty"`
	// AdminToken authenticates the core to the admin API.
	AdminToken string `yaml:"admin_token,omitempty" json:"admin_token,omitempty"`
	// CACertFile and CAKeyFile hold the CA that signs the certificates of
	// hosts the proxy injects credentials on. Generated when empty.
	CACertFile string `yaml:"ca_cert_file,omitempty" json:"ca_cert_file,omitempty"`
	CAKeyFile  string `yaml:"ca_key_file,omitempty" json:"ca_key_file,omitempty"`
	// AllowPrivate lets sandboxes reach every allowlisted host on loopback
	// and private addresses. It is off by default, which stops a sandbox
	// from using the proxy to reach the cluster's or the cloud's internal
	// services. For a forge on a private network, name it in PrivateHosts
	// instead. Link-local addresses (169.254.0.0/16, fe80::/10, 224.0.0.0/24,
	// and ff02::/16 with any flag bits, ff12::/16 to fff2::/16) and the
	// metadata addresses 100.100.100.200 and fd00:ec2::254 are refused
	// whatever this says.
	AllowPrivate bool `yaml:"allow_private,omitempty" json:"allow_private,omitempty"`
	// PrivateHosts are the hostnames, or "*.domain" patterns, that may
	// resolve to loopback and private addresses: a forge or a registry on a
	// private network. Link-local and metadata addresses stay refused. Every
	// other allowlisted host must still resolve to public addresses only. A host here is reachable only when a
	// sandbox's allowlist names it too.
	PrivateHosts []string `yaml:"private_hosts,omitempty" json:"private_hosts,omitempty"`
	// UpstreamCAFile holds extra root certificates (PEM) the proxy trusts
	// when it connects to a host it injects credentials on: a forge with a
	// private CA.
	UpstreamCAFile string `yaml:"upstream_ca_file,omitempty" json:"upstream_ca_file,omitempty"`
	// MaxConnsPerSandbox bounds what one sandbox has open through the proxy
	// at once: tunnels, intercepted connections and plain HTTP requests in
	// flight. One more gets HTTP 429, so one sandbox cannot take the
	// connections of the process the proxy runs in from the others.
	// Default 64.
	MaxConnsPerSandbox int `yaml:"max_conns_per_sandbox,omitempty" json:"max_conns_per_sandbox,omitempty"`
	// IdleTimeout closes a tunnel through which nothing has gone either way
	// for that long, and a sandbox's keep-alive connection to the proxy
	// that sends no request for that long. Default 5m.
	IdleTimeout Duration `yaml:"idle_timeout,omitempty" json:"idle_timeout,omitempty"`
}

// Defaults seed the runtime settings.
type Defaults struct {
	// MergePolicy is draft_only (default), ask or auto_merge.
	MergePolicy string `yaml:"merge_policy,omitempty" json:"merge_policy,omitempty"`
	// SkillsRepo is the shared repository of org-level skills, as
	// forge/owner/name. It is used when the org's skills are edited in git
	// (seed.skills_source.org).
	SkillsRepo string `yaml:"skills_repo,omitempty" json:"skills_repo,omitempty"`
}

// Seed is the initial runtime config.
type Seed struct {
	SkillsSource SkillsSource `yaml:"skills_source,omitempty" json:"skills_source,omitempty"`
	Activation   Activation   `yaml:"activation,omitempty" json:"activation,omitempty"`
}

// SkillsSource says where each scope's skills are edited.
type SkillsSource struct {
	// Org is dashboard (default) or git.
	Org string `yaml:"org,omitempty" json:"org,omitempty"`
	// Repo is git (default) or dashboard.
	Repo string `yaml:"repo,omitempty" json:"repo,omitempty"`
}

// Activation gates a skill going live.
type Activation struct {
	RequireEval     bool    `yaml:"require_eval,omitempty" json:"require_eval,omitempty"`
	MinEvalPassRate float64 `yaml:"min_eval_pass_rate,omitempty" json:"min_eval_pass_rate,omitempty"`
}

// Telemetry configures traces and metrics.
type Telemetry struct {
	// OTLPEndpoint is the OTLP/HTTP endpoint traces are exported to: a base
	// URL (http://collector:4318, which gets /v1/traces) or a full URL. The
	// standard OTEL_EXPORTER_OTLP_ENDPOINT variable works too.
	OTLPEndpoint string `yaml:"otlp_endpoint,omitempty" json:"otlp_endpoint,omitempty"`
	// ServiceName defaults to kojo.
	ServiceName string `yaml:"service_name,omitempty" json:"service_name,omitempty"`
}

// Duration is a time.Duration written as "30m" in YAML and JSON.
type Duration time.Duration

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// MarshalText writes the duration as a string.
func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

// UnmarshalText parses "30m", "2h".
func (d *Duration) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}
