package mcpclient

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// AWSAuth signs every request with AWS Signature Version 4 for service in
// region, with the credentials creds gives at the time (a provider that
// caches, such as the SDK's, makes that cheap). now is the clock
// (time.Now when nil).
//
// The signature is in the headers (Authorization, X-Amz-Date and, for
// temporary credentials, X-Amz-Security-Token), never in the query. It
// covers the method, the path, the query, the host the request is sent to,
// every header the request has at that moment but the five the SDK's
// signer leaves out (Authorization, User-Agent, X-Amzn-Trace-Id, Expect,
// Transfer-Encoding), and the SHA-256 of the body, read through GetBody. A
// request with a body and no GetBody is refused: its body could not be
// hashed without taking it from the request.
func AWSAuth(creds aws.CredentialsProvider, region, service string, now func() time.Time) Auth {
	if now == nil {
		now = time.Now
	}
	return awsAuth{creds: creds, region: region, service: service, now: now, signer: v4.NewSigner()}
}

type awsAuth struct {
	creds           aws.CredentialsProvider
	region, service string
	now             func() time.Time
	signer          *v4.Signer
}

// emptyPayloadHash is the hex SHA-256 of no bytes, the payload hash of a
// request without a body.
const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

var errBodyNotReplayable = errors.New("mcp auth: the request's body cannot be read again to sign it")

// errQueryDoesNotDecode refuses an address whose query has a part that does
// not decode, which SigV4 signing would drop. The query is not quoted: it
// may hold a key.
var errQueryDoesNotDecode = errors.New("mcp auth: the server's address has a query parameter that does not decode, which a SigV4 signature would drop: write it percent-encoded")

// Authorize signs r in place. The signer also writes r's query again in
// SigV4's canonical form (parameters sorted, escaped as SigV4 escapes
// them) and drops a default port from the host it signs (setting r.Host),
// so the request that goes out is exactly the one signed. The signer
// writes it from the parameters that decode and drops the others, so a
// query with a part that does not decode is refused here instead.
func (a awsAuth) Authorize(r *http.Request) error {
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		return errQueryDoesNotDecode
	}
	hash, err := payloadHash(r)
	if err != nil {
		return err
	}
	creds, err := a.creds.Retrieve(r.Context())
	if err != nil {
		return fmt.Errorf("mcp auth: AWS credentials: %w", err)
	}
	return a.signer.SignHTTP(r.Context(), creds, r, hash, a.service, a.region, a.now())
}

// payloadHash is the hex SHA-256 of r's body, read through GetBody so that
// r.Body is left to be sent.
func payloadHash(r *http.Request) (string, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return emptyPayloadHash, nil
	}
	if r.GetBody == nil {
		return "", errBodyNotReplayable
	}
	body, err := r.GetBody()
	if err != nil {
		return "", fmt.Errorf("mcp auth: reading the request's body to sign it: %w", err)
	}
	defer func() { _ = body.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, body); err != nil {
		return "", fmt.Errorf("mcp auth: reading the request's body to sign it: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
