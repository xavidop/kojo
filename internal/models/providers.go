package models

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/auth/credentials"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/firebase/genkit/go/core/api"
	"github.com/firebase/genkit/go/genkit"
	"github.com/firebase/genkit/go/plugins/compat_oai"
	"github.com/firebase/genkit/go/plugins/googlegenai"
	"github.com/openai/openai-go/option"
	bedrock "github.com/xavidop/genkit-aws-bedrock-go"

	"github.com/xavidop/kojo/internal/config"
)

// provider is a provider plugin the embedded gateway loaded. The plugin's
// name in Genkit is kōjō's name of the provider.
type provider struct {
	// defineModel and defineEmbedder register a model or an embedder with
	// a plugin that cannot resolve names on its own. Tiers change at
	// runtime, so models are registered at their first call. Nil for the
	// plugins that resolve any name.
	defineModel    func(g *genkit.Genkit, model string)
	defineEmbedder func(g *genkit.Genkit, model string)
	// credentials resolves the provider's credentials and says where they
	// come from, never what they are. Doctor calls it.
	credentials func(ctx context.Context) (string, error)
}

// bedrockTimeout bounds one Bedrock call. The plugin's default, 30 seconds,
// is shorter than a long answer of a large model takes.
const bedrockTimeout = 10 * time.Minute

// vertexAPIVersion is the Vertex AI API version Genkit's plugin is written
// against. It is pinned, so that a genai SDK release that changes its
// default (as it did for the Gemini API, from v1beta to v1) or
// GOOGLE_GENAI_API_VERSION in the environment cannot move it.
const vertexAPIVersion = "v1beta1"

// cloudPlatformScope is the OAuth scope Vertex AI accepts.
const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

// azureScope is the Microsoft Entra ID scope of the v1 API of Azure OpenAI
// and Microsoft Foundry.
const azureScope = "https://ai.azure.com/.default"

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// newVertexAI sets up Gemini on Vertex AI. It returns the reason it did not
// when the provider is not configured or its credentials are not found.
func newVertexAI(cfg config.VertexAI, getenv func(string) string) (api.Plugin, *provider, string) {
	project := first(cfg.Project, getenv("GOOGLE_CLOUD_PROJECT"))
	location := first(cfg.Location, getenv("GOOGLE_CLOUD_LOCATION"), getenv("GOOGLE_CLOUD_REGION"))
	switch {
	case project == "":
		return nil, nil, "has no project configured (models.providers.vertexai.project or GOOGLE_CLOUD_PROJECT)"
	case location == "":
		return nil, nil, "has no location configured (models.providers.vertexai.location, GOOGLE_CLOUD_LOCATION or GOOGLE_CLOUD_REGION)"
	}
	// Application Default Credentials are looked up here rather than in the
	// plugin, which panics without them: a provider without credentials is
	// reported at call time and by doctor, like a provider without a key.
	cred, err := credentials.DetectDefault(&credentials.DetectOptions{Scopes: []string{cloudPlatformScope}})
	if err != nil {
		return nil, nil, fmt.Sprintf("found no Google Cloud credentials: %v", err)
	}
	p := &googlegenai.VertexAI{
		ProjectID:   project,
		Location:    location,
		Credentials: cred,
		APIVersion:  vertexAPIVersion,
		BaseURL:     cfg.BaseURL,
	}
	return p, &provider{
		credentials: func(ctx context.Context) (string, error) {
			if _, err := cred.Token(ctx); err != nil {
				return "", err
			}
			return fmt.Sprintf("Google Cloud credentials give a token for project %s, location %s", project, location), nil
		},
	}, ""
}

// newAzure sets up Azure OpenAI or Microsoft Foundry through their
// OpenAI-compatible v1 API, with Genkit's compat_oai plugin. A model name is
// a deployment name, sent as the request's model.
func newAzure(cfg config.Azure, getenv func(string) string, cred azcore.TokenCredential) (api.Plugin, *provider, string) {
	endpoint := first(cfg.Endpoint, getenv("AZURE_OPENAI_ENDPOINT"))
	if endpoint == "" {
		return nil, nil, "has no endpoint configured (models.providers.azure.endpoint or AZURE_OPENAI_ENDPOINT)"
	}
	// The loader checked kojo.yaml's; this one may come from the environment.
	if err := config.ProviderURL(endpoint); err != nil {
		return nil, nil, fmt.Sprintf("has an unusable endpoint: %v", err)
	}
	p := &compat_oai.OpenAICompatible{Provider: "azure", BaseURL: azureV1(endpoint)}
	prov := &provider{
		// compat_oai resolves any model name, but registers no embedder.
		defineEmbedder: func(g *genkit.Genkit, model string) {
			if genkit.LookupEmbedder(g, "azure/"+model) == nil {
				genkit.RegisterAction(g, p.NewEmbedder(model, nil))
			}
		},
	}
	key, keySource := cfg.APIKey, "kojo.yaml"
	if key == "" {
		key, keySource = getenv("AZURE_OPENAI_API_KEY"), "AZURE_OPENAI_API_KEY"
	}
	if key != "" {
		// Azure's own header for a key. The plugin sends no Authorization
		// header without an APIKey of its own.
		p.Opts = []option.RequestOption{option.WithHeader("api-key", key)}
		prov.credentials = func(context.Context) (string, error) {
			return "an API key from " + keySource, nil
		}
		return p, prov, ""
	}
	if cred == nil {
		def, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			return nil, nil, fmt.Sprintf("has no API key and cannot use Microsoft Entra ID: %v", err)
		}
		cred = def
	}
	tokens := &entraTokens{cred: cred}
	p.Opts = []option.RequestOption{option.WithMiddleware(tokens.middleware)}
	prov.credentials = func(ctx context.Context) (string, error) {
		if _, err := tokens.get(ctx); err != nil {
			return "", err
		}
		return "Microsoft Entra ID gives a token for " + azureScope, nil
	}
	return p, prov, ""
}

// azureV1 is the base URL of the v1 API of an Azure endpoint. An endpoint
// that already names it is kept.
func azureV1(endpoint string) string {
	base := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(base, "/openai/v1") {
		base += "/openai/v1"
	}
	return base + "/"
}

// entraTokens puts a Microsoft Entra ID token on each request, fetching a
// new one shortly before the last one expires.
type entraTokens struct {
	cred azcore.TokenCredential

	mu    sync.Mutex
	token azcore.AccessToken
}

func (t *entraTokens) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	fresh := t.token.Token != "" && now.Add(5*time.Minute).Before(t.token.ExpiresOn) &&
		(t.token.RefreshOn.IsZero() || now.Before(t.token.RefreshOn))
	if !fresh {
		tok, err := t.cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{azureScope}})
		if err != nil {
			return "", err
		}
		t.token = tok
	}
	return t.token.Token, nil
}

func (t *entraTokens) middleware(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	tok, err := t.get(req.Context())
	if err != nil {
		return nil, fmt.Errorf("azure: Microsoft Entra ID: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return next(req)
}

// newBedrock sets up Amazon Bedrock with the AWS SDK's default credential
// chain.
func newBedrock(ctx context.Context, cfg config.Bedrock, getenv func(string) string) (api.Plugin, *provider, string) {
	region := first(cfg.Region, getenv("AWS_REGION"), getenv("AWS_DEFAULT_REGION"))
	if region == "" {
		return nil, nil, "has no region configured (models.providers.bedrock.region, AWS_REGION or AWS_DEFAULT_REGION)"
	}
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}
	if cfg.Profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(cfg.Profile))
	}
	// Reads the environment and the shared config files; credentials are
	// fetched at the first call.
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, nil, fmt.Sprintf("cannot load the AWS configuration: %v", err)
	}
	if cfg.Endpoint != "" {
		awsCfg.BaseEndpoint = aws.String(cfg.Endpoint)
	}
	p := &bedrock.Bedrock{AWSConfig: &awsCfg, RequestTimeout: bedrockTimeout}
	return p, &provider{
		defineModel: func(g *genkit.Genkit, model string) {
			if !bedrock.IsDefinedModel(g, model) {
				p.DefineModel(g, bedrock.ModelDefinition{Name: model, Type: "chat"}, nil)
			}
		},
		defineEmbedder: func(g *genkit.Genkit, model string) {
			if genkit.LookupEmbedder(g, "bedrock/"+model) == nil {
				p.DefineEmbedder(g, model)
			}
		},
		credentials: func(ctx context.Context) (string, error) {
			// The Bedrock client reads a Bedrock API key from the process
			// environment itself and prefers it to the credential chain.
			if os.Getenv("AWS_BEARER_TOKEN_BEDROCK") != "" {
				return "a Bedrock API key from AWS_BEARER_TOKEN_BEDROCK, region " + region, nil
			}
			if awsCfg.Credentials == nil {
				return "", errors.New("the AWS credential chain found no credentials")
			}
			c, err := awsCfg.Credentials.Retrieve(ctx)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("AWS credentials from %s, region %s", c.Source, region), nil
		},
	}, ""
}
