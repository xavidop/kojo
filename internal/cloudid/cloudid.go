// Package cloudid finds the cloud identities the kōjō process runs with
// (the AWS SDK's default credential chain, Google's Application Default
// Credentials, Azure's DefaultAzureCredential) and gives what a request
// needs from them: AWS credentials, a Google access or ID token, a
// Microsoft Entra ID token. The model gateway and the MCP client both use
// it. It imports nothing of kōjō.
package cloudid

import (
	"context"
	"errors"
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

// Sources makes the credentials of the process's cloud identities. Each
// finds the identity when it is called, and fails when there is none. A
// Token it returns asks the cloud's library for a token at each call;
// keeping tokens between calls is the caller's part.
type Sources struct {
	// AWS is the default chain's credentials for region, or those of the
	// role roleARN assumed with them when roleARN is not empty.
	AWS func(ctx context.Context, region, roleARN string) (aws.CredentialsProvider, error)
	// Google gives access tokens for scopes.
	Google func(ctx context.Context, scopes []string) (Token, error)
	// GoogleID gives ID tokens whose audience is audience. Default's needs
	// a service account's credentials (a key file, impersonation, workload
	// identity federation or the metadata server): the idtoken package
	// refuses a person's gcloud login (authorized_user credentials).
	GoogleID func(ctx context.Context, audience string) (Token, error)
	// Azure gives Microsoft Entra ID tokens for scope.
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
			cred, err := idtoken.NewCredentials(&idtoken.Options{Audience: audience})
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

// roleExpiryWindow is how long before they expire a role's credentials are
// fetched again.
const roleExpiryWindow = time.Minute

var errNoAWSCredentials = errors.New("the AWS credential chain found no credentials")

// defaultAWS is Sources.AWS for the default chain. A role is assumed with
// the chain's credentials through STS, at the first Retrieve and again a
// minute before the role's credentials expire.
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
	role := stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleARN)
	return aws.NewCredentialsCache(role, func(o *aws.CredentialsCacheOptions) {
		o.ExpiryWindow = roleExpiryWindow
	}), nil
}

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
