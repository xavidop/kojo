// Package cloudid finds the cloud identities the kōjō process runs with
// (the AWS SDK's default credential chain, Google's Application Default
// Credentials, Azure's DefaultAzureCredential) and gives what a request
// needs from them: AWS credentials, a Google access or ID token, a
// Microsoft Entra ID token. The model gateway and the MCP client both use
// it. It imports nothing of kōjō.
package cloudid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/auth/credentials/idtoken"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// AWSConfig loads the AWS SDK's configuration for region from the
// environment and the shared config files, with the shared config profile
// profile when it is not empty. Credentials are not fetched here: the
// configuration's provider fetches them at its first Retrieve.
func AWSConfig(ctx context.Context, region, profile string) (aws.Config, error) {
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}
	if profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(profile))
	}
	return awsconfig.LoadDefaultConfig(ctx, opts...)
}

// GoogleDefault finds Application Default Credentials for scopes. No token
// is fetched here. The lookup takes no context: it reads the environment
// and files, and only when they name no credentials asks whether a
// metadata server is there, with the library's own short timeout.
func GoogleDefault(_ context.Context, scopes ...string) (*auth.Credentials, error) {
	return credentials.DetectDefault(&credentials.DetectOptions{Scopes: scopes})
}

// AzureDefault is Azure's DefaultAzureCredential, which tries the
// environment, workload identity, managed identity and the developer
// tools' logins in turn when a token is asked for.
func AzureDefault() (azcore.TokenCredential, error) {
	return azidentity.NewDefaultAzureCredential(nil)
}

// Token gives a token and when it expires (zero when that is not known).
type Token func(ctx context.Context) (value string, expiry time.Time, err error)

// Sources makes the credentials of the process's cloud identities. When
// each fails differs, and a caller has to handle both:
//
//   - Google and GoogleID look the identity up when called, and fail there
//     when they find none (no key file, no metadata server). An identity
//     found whose token is then refused fails at the Token's call.
//   - AWS and Azure do not fail when called for want of an identity: the
//     AWS chain always ends with the instance metadata service, and
//     DefaultAzureCredential keeps a credential that cannot be built (by
//     default managed identity is one of them; AZURE_TOKEN_CREDENTIALS may
//     narrow the chain to developer tools or to one credential) as an
//     error its GetToken returns. Azure fails when called only for a value
//     of AZURE_TOKEN_CREDENTIALS it does not know. A missing identity, or
//     a role that cannot be assumed, fails at the first Retrieve or at the
//     Token's call, that is during the request.
//
// A Token asks the cloud's library for a token at each call; keeping
// tokens between calls is the caller's part.
type Sources struct {
	// AWS is the default chain's credentials for region, or those of the
	// role roleARN assumed with them when roleARN is not empty. It fails
	// when called only when the SDK's configuration does not load (a
	// shared config file that does not parse, for example); the
	// credentials themselves are fetched, and fail, at Retrieve.
	AWS func(ctx context.Context, region, roleARN string) (aws.CredentialsProvider, error)
	// Google gives access tokens for scopes. It fails when called when
	// Application Default Credentials are not found.
	Google func(ctx context.Context, scopes []string) (Token, error)
	// GoogleID gives ID tokens whose audience is audience. It fails when
	// called when no credentials are found, and when
	// GOOGLE_APPLICATION_CREDENTIALS names a file that cannot be read.
	// Default's needs a service account's credentials (a key file,
	// impersonation, workload identity federation or the metadata server):
	// the idtoken package refuses a person's gcloud login (authorized_user
	// credentials).
	GoogleID func(ctx context.Context, audience string) (Token, error)
	// Azure gives Microsoft Entra ID tokens for scope. It fails when called
	// only when AZURE_TOKEN_CREDENTIALS names no credential; a missing
	// identity fails at the Token's call.
	Azure func(ctx context.Context, scope string) (Token, error)
}

// Default is the process's own identities, found as AWSConfig,
// GoogleDefault and AzureDefault find them.
func Default() Sources {
	return Sources{
		AWS: defaultAWS,
		Google: func(ctx context.Context, scopes []string) (Token, error) {
			cred, err := GoogleDefault(ctx, scopes...)
			if err != nil {
				return nil, err
			}
			return googleToken(cred), nil
		},
		GoogleID: func(_ context.Context, audience string) (Token, error) {
			cred, err := googleIDCredentials(audience)
			if err != nil {
				return nil, err
			}
			return googleToken(cred), nil
		},
		Azure: func(ctx context.Context, scope string) (Token, error) {
			cred, err := AzureDefault()
			if err != nil {
				return nil, err
			}
			return azureToken(cred)(ctx, scope)
		},
	}
}

// roleSessionName is the session name of an assumed role.
const roleSessionName = "kojo"

// roleExpiryWindow is how long before they expire a role's credentials are
// fetched again.
const roleExpiryWindow = time.Minute

var errNoAWSCredentials = errors.New("the AWS credential chain found no credentials")

// defaultAWS is Sources.AWS for the default chain. A role is assumed with
// the chain's credentials through STS, at the first Retrieve and again a
// minute before the role's credentials expire. LoadDefaultConfig always
// sets a provider (the instance metadata service last), so the check for
// none is only a guard: a nil provider would panic at Retrieve.
func defaultAWS(ctx context.Context, region, roleARN string) (aws.CredentialsProvider, error) {
	cfg, err := AWSConfig(ctx, region, "")
	if err != nil {
		return nil, err
	}
	if cfg.Credentials == nil {
		return nil, errNoAWSCredentials
	}
	if roleARN == "" {
		return cfg.Credentials, nil
	}
	role := stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleARN, func(o *stscreds.AssumeRoleOptions) {
		// The SDK's default is aws-go-sdk-<time>; a fixed name says in
		// CloudTrail who assumed the role.
		o.RoleSessionName = roleSessionName
	})
	return aws.NewCredentialsCache(role, func(o *aws.CredentialsCacheOptions) {
		o.ExpiryWindow = roleExpiryWindow
	}), nil
}

// googleIDCredentials is idtoken.NewCredentials for audience, except that a
// file GOOGLE_APPLICATION_CREDENTIALS names is read here, and one that
// cannot be read is an error. idtoken.NewCredentials drops that read error
// and, on Google Cloud, takes the metadata server's service account: a
// mistyped path would present another identity than the one configured.
// The file is passed to idtoken.NewCredentialsFromJSON with the type it
// states, because Options.CredentialsJSON is deprecated; the file is the
// process's own configuration, which idtoken.NewCredentials would also
// take whatever its type.
func googleIDCredentials(audience string) (*auth.Credentials, error) {
	opts := &idtoken.Options{Audience: audience}
	path := os.Getenv(googleCredentialsEnv)
	if path == "" {
		return idtoken.NewCredentials(opts)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the file %s names: %w", googleCredentialsEnv, err)
	}
	var file struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(b, &file) != nil || file.Type == "" {
		return nil, fmt.Errorf("the file %s names is not a JSON credentials file with a type", googleCredentialsEnv)
	}
	return idtoken.NewCredentialsFromJSON(credentials.CredType(file.Type), b, opts)
}

// googleCredentialsEnv names the key file of Application Default
// Credentials.
const googleCredentialsEnv = "GOOGLE_APPLICATION_CREDENTIALS"

// googleToken gives cred's tokens.
func googleToken(cred *auth.Credentials) Token {
	return func(ctx context.Context) (string, time.Time, error) {
		tok, err := cred.Token(ctx)
		if err != nil {
			return "", time.Time{}, err
		}
		return tok.Value, tok.Expiry, nil
	}
}

// azureToken is Sources.Azure over cred: its tokens for exactly the one
// scope asked for.
func azureToken(cred azcore.TokenCredential) func(ctx context.Context, scope string) (Token, error) {
	return func(_ context.Context, scope string) (Token, error) {
		return func(ctx context.Context) (string, time.Time, error) {
			tok, err := cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{scope}})
			if err != nil {
				return "", time.Time{}, err
			}
			return tok.Token, tok.ExpiresOn, nil
		}, nil
	}
}
