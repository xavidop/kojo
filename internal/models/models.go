// Package models is kōjō's model gateway client. Every model call of the
// factory goes through a Gateway, which maps a tier (fast, strong) to a
// concrete model, falls back to the tier's alternatives, rate-limits, and
// prices each call. The gateway is built on Genkit Go and runs embedded in
// the kōjō process, calling providers directly, or in front of an external
// OpenAI-compatible gateway such as hikyaku.
package models

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/xavidop/kojo/internal/config"
)

// Roles of a message.
const (
	RoleUser  = "user"
	RoleModel = "model"
	RoleTool  = "tool"
)

// Message is one turn of a conversation. It is what session checkpoints
// store, so it is plain JSON.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text,omitempty"`
	// ToolCalls are the tools a model message asks for.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ToolResults are the answers of a tool message.
	ToolResults []ToolResult `json:"tool_results,omitempty"`
	// Raw is the provider's own form of a model message. Some providers
	// attach data to a turn (reasoning signatures) that must be sent back
	// unchanged; Raw keeps it across checkpoints.
	Raw json.RawMessage `json:"raw,omitempty"`
}

// ToolCall is a model asking for a tool.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ToolResult answers a ToolCall.
type ToolResult struct {
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	Output json.RawMessage `json:"output"`
}

// ToolDef describes a tool to the model.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
}

// Request is one model call.
type Request struct {
	// Tier names the tier; Settings resolve it. A session passes the
	// settings of its own config snapshot, so a tier change in the dashboard
	// applies to new sessions only.
	Tier     string
	Settings config.ModelSettings
	System   string
	Messages []Message
	Tools    []ToolDef
	// Schema asks for a JSON object of this shape as the answer.
	Schema map[string]any
	// Purpose says who is calling: orchestrator, subagent:<skill>,
	// judge:<skill>, risk. The mock provider picks recordings by it.
	Purpose   string
	SessionID string
}

// Response is what the model answered.
type Response struct {
	Message Message
	// Model is the provider/model that answered (a fallback, possibly).
	Model     string
	TokensIn  int64
	TokensOut int64
	CostUSD   float64
}

// ErrNoEmbedder is returned by Embed when no embedder is configured. Team
// memory then searches by full text.
var ErrNoEmbedder = errors.New("models: no embedder configured")

// Gateway is the model gateway.
type Gateway interface {
	// Generate runs one model turn. Tool calls are returned, not executed:
	// the caller runs them and records each as a step.
	Generate(ctx context.Context, req Request) (*Response, error)
	// Embed returns one vector per text.
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	// Check verifies a tier's model answers. It is what kojo doctor runs.
	Check(ctx context.Context, settings config.ModelSettings, tier string) error
	// CheckProviders verifies, for each provider that a tier, a fallback
	// or the embedder uses, or that kojo.yaml configures, that its
	// credentials resolve and that one of its models answers. Only the
	// embedded gateway has providers: the others return nothing.
	CheckProviders(ctx context.Context, settings config.ModelSettings) []ProviderCheck
	// Mode describes the gateway for doctor: "embedded", "replay", or the
	// external gateway's URL.
	Mode() string
}

// ProviderCheck is the result of checking one provider.
type ProviderCheck struct {
	Provider string
	// Used is false for a provider kojo.yaml configures and nothing uses.
	Used bool
	// Detail says where the credentials came from and which model
	// answered. It never holds a credential.
	Detail string
	Err    error
}

// Cost prices a call with the tier's configured price. Without one it is 0.
func Cost(p *config.Price, tokensIn, tokensOut int64) float64 {
	if p == nil {
		return 0
	}
	return (float64(tokensIn)*p.InputPerMTok + float64(tokensOut)*p.OutputPerMTok) / 1e6
}

// UserText builds a user message.
func UserText(text string) Message { return Message{Role: RoleUser, Text: text} }
