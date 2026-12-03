// Package modelstest fakes the HTTP APIs of the cloud model providers the
// embedded gateway calls: Azure OpenAI's v1 API, Amazon Bedrock's Converse
// and InvokeModel, and Vertex AI's generateContent with a Google OAuth token
// endpoint. Each fake records the requests it gets, answers a request that
// offers tools with a call of the first tool and any other with "OK", and
// can be told to fail. They cover what kōjō sends and reads, not the APIs.
package modelstest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Request is one request a fake received.
type Request struct {
	Method string
	// Path is the decoded path; RawPath is as sent.
	Path    string
	RawPath string
	Header  http.Header
	Body    map[string]any
}

// Server is a fake provider API.
type Server struct {
	URL string

	mu       sync.Mutex
	requests []Request
	failWith int
	failBody string
}

// Requests returns what the fake received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Last returns the last request whose path contains part.
func (s *Server) Last(part string) (Request, bool) {
	reqs := s.Requests()
	for i := len(reqs) - 1; i >= 0; i-- {
		if strings.Contains(reqs[i].Path, part) {
			return reqs[i], true
		}
	}
	return Request{}, false
}

// Fail makes every model and embedding request answer with this status and
// body; 0 turns it off. Token requests still succeed.
func (s *Server) Fail(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failWith, s.failBody = status, body
}

func start(t *testing.T, serve func(w http.ResponseWriter, r Request)) *Server {
	t.Helper()
	s := &Server{}
	srv := httptest.NewServer(s.handler(serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

func (s *Server) handler(serve func(w http.ResponseWriter, r Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := Request{Method: r.Method, Path: r.URL.Path, RawPath: r.URL.EscapedPath(), Header: r.Header.Clone()}
		_ = json.Unmarshal(raw, &req.Body)
		if req.Body == nil && len(raw) > 0 {
			// A form (the OAuth token request): keep its fields.
			req.Body = map[string]any{"form": string(raw)}
		}
		s.mu.Lock()
		s.requests = append(s.requests, req)
		status, body := s.failWith, s.failBody
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != 0 && !strings.HasSuffix(r.URL.Path, "/token") {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
		serve(w, req)
	})
}

func reply(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(v)
}

// firstTool returns the name of the first tool an OpenAI-style or a
// Bedrock request offers, or "".
func firstTool(body map[string]any) string {
	if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
		fn, _ := tools[0].(map[string]any)["function"].(map[string]any)
		name, _ := fn["name"].(string)
		return name
	}
	if cfg, ok := body["toolConfig"].(map[string]any); ok {
		tools, _ := cfg["tools"].([]any)
		if len(tools) > 0 {
			spec, _ := tools[0].(map[string]any)["toolSpec"].(map[string]any)
			name, _ := spec["name"].(string)
			return name
		}
	}
	return ""
}

// Azure fakes the v1 API of an Azure OpenAI or Foundry resource:
// POST /openai/v1/chat/completions and /openai/v1/embeddings.
func Azure(t *testing.T) *Server {
	return start(t, func(w http.ResponseWriter, r Request) {
		switch r.Path {
		case "/openai/v1/chat/completions":
			msg := map[string]any{"role": "assistant", "content": "OK"}
			finish := "stop"
			if tool := firstTool(r.Body); tool != "" {
				msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
					"id": "call_azure_1", "type": "function",
					"function": map[string]any{"name": tool, "arguments": `{"path":"main.go"}`},
				}}}
				finish = "tool_calls"
			}
			reply(w, map[string]any{
				"id": "chatcmpl-1", "object": "chat.completion", "created": 1, "model": r.Body["model"],
				"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
				"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 3, "total_tokens": 14},
			})
		case "/openai/v1/embeddings":
			inputs, _ := r.Body["input"].([]any)
			data := make([]any, len(inputs))
			for i := range inputs {
				data[i] = map[string]any{"object": "embedding", "index": i, "embedding": []float64{0.1, 0.2, float64(i)}}
			}
			reply(w, map[string]any{"object": "list", "data": data, "model": r.Body["model"],
				"usage": map[string]any{"prompt_tokens": 2, "total_tokens": 2}})
		default:
			w.WriteHeader(http.StatusNotFound)
			reply(w, map[string]any{"error": map[string]any{"code": "404", "message": "Resource not found"}})
		}
	})
}

// Bedrock fakes Bedrock Runtime: POST /model/{id}/converse, and
// /model/{id}/invoke for Amazon Titan text embeddings.
func Bedrock(t *testing.T) *Server {
	return start(t, bedrock)
}

// BedrockTLS is Bedrock over https, which a Bedrock API key needs. It
// returns the file of the certificate to trust (AWS_CA_BUNDLE).
func BedrockTLS(t *testing.T) (*Server, string) {
	t.Helper()
	s := &Server{}
	srv := httptest.NewTLSServer(s.handler(bedrock))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	ca := filepath.Join(t.TempDir(), "ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	return s, ca
}

func bedrock(w http.ResponseWriter, r Request) {
	switch {
	case strings.HasPrefix(r.Path, "/model/") && strings.HasSuffix(r.Path, "/converse"):
		content := []any{map[string]any{"text": "OK"}}
		stop := "end_turn"
		if tool := firstTool(r.Body); tool != "" {
			content = []any{map[string]any{"toolUse": map[string]any{
				"toolUseId": "tooluse_bedrock_1", "name": tool, "input": map[string]any{"path": "main.go"},
			}}}
			stop = "tool_use"
		}
		reply(w, map[string]any{
			"output":     map[string]any{"message": map[string]any{"role": "assistant", "content": content}},
			"stopReason": stop,
			"usage":      map[string]any{"inputTokens": 12, "outputTokens": 7, "totalTokens": 19},
			"metrics":    map[string]any{"latencyMs": 5},
		})
	case strings.HasPrefix(r.Path, "/model/") && strings.HasSuffix(r.Path, "/invoke"):
		reply(w, map[string]any{"embedding": []float64{0.3, 0.2, 0.1}, "inputTextTokenCount": 2})
	default:
		w.WriteHeader(http.StatusNotFound)
		reply(w, map[string]any{"message": "not found"})
	}
}

// VertexToken is the access token the Vertex fake's token endpoint issues.
const VertexToken = "ya29.fake-vertex-access-token"

// Vertex fakes Vertex AI under /v1beta1/projects/{p}/locations/{l}/publishers/google/models/{m}
// (generateContent, and predict and embedContent for embeddings) and an
// OAuth token endpoint at /token, for the key file of VertexCredentials.
func Vertex(t *testing.T) *Server {
	return start(t, func(w http.ResponseWriter, r Request) {
		switch {
		case r.Path == "/token":
			reply(w, map[string]any{"access_token": VertexToken, "expires_in": 3600, "token_type": "Bearer"})
		case strings.HasSuffix(r.Path, ":generateContent"):
			part := map[string]any{"text": "OK"}
			if tools, ok := r.Body["tools"].([]any); ok && len(tools) > 0 {
				decls, _ := tools[0].(map[string]any)["functionDeclarations"].([]any)
				if len(decls) > 0 {
					name, _ := decls[0].(map[string]any)["name"].(string)
					part = map[string]any{"functionCall": map[string]any{"name": name, "args": map[string]any{"path": "main.go"}}}
				}
			}
			reply(w, map[string]any{
				"candidates":    []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{part}}, "finishReason": "STOP"}},
				"usageMetadata": map[string]any{"promptTokenCount": 9, "candidatesTokenCount": 2, "totalTokenCount": 11},
			})
		case strings.HasSuffix(r.Path, ":predict"):
			instances, _ := r.Body["instances"].([]any)
			preds := make([]any, len(instances))
			for i := range instances {
				preds[i] = map[string]any{"embeddings": map[string]any{"values": []float64{0.5, 0.5, float64(i)}}}
			}
			reply(w, map[string]any{"predictions": preds})
		case strings.HasSuffix(r.Path, ":embedContent"):
			reply(w, map[string]any{"embedding": map[string]any{"values": []float64{0.5, 0.5, 0}}})
		default:
			w.WriteHeader(http.StatusNotFound)
			reply(w, map[string]any{"error": map[string]any{"code": 404, "message": "not found: " + r.Path}})
		}
	})
}

// VertexCredentials writes a service account key file whose token endpoint
// is the fake's, and returns its path: point GOOGLE_APPLICATION_CREDENTIALS
// at it and Application Default Credentials get their token from the fake.
func VertexCredentials(t *testing.T, s *Server) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	file := map[string]string{
		"type":           "service_account",
		"project_id":     "acme-models",
		"private_key_id": "fake-key-id",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "kojo@acme-models.iam.gserviceaccount.com",
		"client_id":      "1234567890",
		"token_uri":      s.URL + "/token",
	}
	raw, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "service-account.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// AWSCredentials gives the AWS SDK's default chain static credentials from
// the environment and nothing else to find: no shared config files, no
// instance metadata, no Bedrock API key, no endpoint override.
func AWSCredentials(t *testing.T, keyID, secret string) {
	t.Helper()
	none := filepath.Join(t.TempDir(), "absent")
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID":                keyID,
		"AWS_SECRET_ACCESS_KEY":            secret,
		"AWS_SESSION_TOKEN":                "",
		"AWS_PROFILE":                      "",
		"AWS_REGION":                       "",
		"AWS_DEFAULT_REGION":               "",
		"AWS_CONFIG_FILE":                  none,
		"AWS_SHARED_CREDENTIALS_FILE":      none,
		"AWS_EC2_METADATA_DISABLED":        "true",
		"AWS_BEARER_TOKEN_BEDROCK":         "",
		"AWS_ENDPOINT_URL":                 "",
		"AWS_ENDPOINT_URL_BEDROCK_RUNTIME": "",
		"AWS_WEB_IDENTITY_TOKEN_FILE":      "",
		"AWS_ROLE_ARN":                     "",
	} {
		t.Setenv(k, v)
	}
}

// GoogleCredentials points Application Default Credentials at a key file
// whose tokens come from the Vertex fake, and clears the variables that
// would change where requests go.
func GoogleCredentials(t *testing.T, s *Server) {
	t.Helper()
	for k, v := range map[string]string{
		"GOOGLE_APPLICATION_CREDENTIALS": VertexCredentials(t, s),
		"GOOGLE_CLOUD_QUOTA_PROJECT":     "",
		"GOOGLE_VERTEX_BASE_URL":         "",
		"GOOGLE_API_KEY":                 "",
		"GEMINI_API_KEY":                 "",
		"GOOGLE_GENAI_USE_VERTEXAI":      "",
	} {
		t.Setenv(k, v)
	}
}

// VertexPath is the path of a Vertex AI model method under the pinned API
// version.
func VertexPath(project, location, model, method string) string {
	return fmt.Sprintf("/v1beta1/projects/%s/locations/%s/publishers/google/models/%s:%s", project, location, model, method)
}
