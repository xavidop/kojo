package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/firebase/genkit/go/ai"
	"github.com/firebase/genkit/go/core/api"
	"go.yaml.in/yaml/v3"
)

// mockModel is the Genkit name of the replay model.
const mockModel = "mock/replay"

// Recording is a scripted conversation the mock provider replays: the dev
// stacks, the end-to-end tests and the skill evals in CI run on these, with
// no network and no keys.
//
// A recording is chosen by Purpose (who is calling) and, when set, Match (a
// substring of the prompt). The reply to give is the turn whose index equals
// the number of model messages already in the conversation, so replay is
// stateless: a session resumed from a checkpoint gets the same answers.
type Recording struct {
	// Purpose is orchestrator, subagent:<skill>, judge:<skill>, risk or
	// doctor. A trailing * matches any suffix: "judge:*".
	Purpose string `yaml:"purpose" json:"purpose"`
	// Match must be contained in the system prompt or the user messages.
	Match string `yaml:"match,omitempty" json:"match,omitempty"`
	Turns []Turn `yaml:"turns" json:"turns"`
	// RepeatLast answers with the last turn once the turns are used up,
	// instead of failing.
	RepeatLast bool `yaml:"repeat_last,omitempty" json:"repeat_last,omitempty"`
}

// Turn is one recorded model reply.
type Turn struct {
	Text      string         `yaml:"text,omitempty" json:"text,omitempty"`
	ToolCalls []RecordedCall `yaml:"tool_calls,omitempty" json:"tool_calls,omitempty"`
	// JSON is a structured answer (a judge's verdict).
	JSON      any   `yaml:"json,omitempty" json:"json,omitempty"`
	TokensIn  int64 `yaml:"tokens_in,omitempty" json:"tokens_in,omitempty"`
	TokensOut int64 `yaml:"tokens_out,omitempty" json:"tokens_out,omitempty"`
}

// RecordedCall is a recorded tool call.
type RecordedCall struct {
	Name  string         `yaml:"name" json:"name"`
	Input map[string]any `yaml:"input,omitempty" json:"input,omitempty"`
}

// LoadRecordings reads every .yaml file of dir (recursively). Each file is a
// list of recordings.
func LoadRecordings(dir string) ([]Recording, error) {
	if dir == "" {
		return nil, errors.New("models: the mock provider needs models.recordings")
	}
	var files []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml")) {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("models: recordings: %w", err)
	}
	sort.Strings(files)
	var out []Recording
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var recs []Recording
		if err := yaml.Unmarshal(b, &recs); err != nil {
			return nil, fmt.Errorf("models: recording %s: %w", f, err)
		}
		for i, r := range recs {
			if r.Purpose == "" || len(r.Turns) == 0 {
				return nil, fmt.Errorf("models: recording %s[%d] needs a purpose and at least one turn", f, i)
			}
		}
		out = append(out, recs...)
	}
	// The more specific recording wins: those with a Match are tried first.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Match != "" && out[j].Match == "" })
	return out, nil
}

// mockPlugin is the Genkit plugin of the replay model.
type mockPlugin struct {
	recordings []Recording
}

func (*mockPlugin) Name() string { return "mock" }

func (p *mockPlugin) Init(context.Context) []api.Action {
	supports := &ai.ModelSupports{Multiturn: true, SystemRole: true, Tools: true, ToolChoice: true, Output: []string{"json", "text"}}
	return []api.Action{
		ai.NewModelAction[any](mockModel, &ai.ModelOptions{Label: "kōjō replay", Supports: supports}, p.generate),
	}
}

func purposeMatches(pattern, purpose string) bool {
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(purpose, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == purpose
}

func (p *mockPlugin) generate(_ context.Context, req *ai.ModelRequest, cfg any, _ ai.ModelStreamCallback) (*ai.ModelResponse, error) {
	purpose := ""
	for _, c := range []any{cfg, req.Config} {
		if m, ok := c.(map[string]any); ok {
			if s, ok := m["purpose"].(string); ok && s != "" {
				purpose = s
			}
		}
	}
	var prompt strings.Builder
	turn := 0
	for _, m := range req.Messages {
		switch m.Role {
		case ai.RoleModel:
			turn++
		case ai.RoleSystem, ai.RoleUser:
			for _, part := range m.Content {
				if part.IsText() {
					prompt.WriteString(part.Text)
					prompt.WriteByte('\n')
				}
			}
		}
	}
	if purpose == "doctor" {
		return reply(req, Turn{Text: "OK"})
	}
	haystack := prompt.String()
	for _, r := range p.recordings {
		if !purposeMatches(r.Purpose, purpose) || (r.Match != "" && !strings.Contains(haystack, r.Match)) {
			continue
		}
		switch {
		case turn < len(r.Turns):
			return reply(req, r.Turns[turn])
		case r.RepeatLast:
			return reply(req, r.Turns[len(r.Turns)-1])
		}
		return nil, fmt.Errorf("mock model: the recording for %q (match %q) has %d turns but turn %d was asked for",
			r.Purpose, r.Match, len(r.Turns), turn+1)
	}
	var known []string
	for _, r := range p.recordings {
		known = append(known, r.Purpose)
	}
	return nil, fmt.Errorf("mock model: no recording for purpose %q (recorded: %s). Record one with `make record` or add it to the recordings directory",
		purpose, strings.Join(known, ", "))
}

func reply(req *ai.ModelRequest, t Turn) (*ai.ModelResponse, error) {
	var parts []*ai.Part
	switch {
	case t.JSON != nil:
		b, err := json.Marshal(normalizeYAML(t.JSON))
		if err != nil {
			return nil, err
		}
		parts = append(parts, ai.NewJSONPart(string(b)))
	case t.Text != "":
		parts = append(parts, ai.NewTextPart(t.Text))
	}
	for i, c := range t.ToolCalls {
		in := any(map[string]any{})
		if c.Input != nil {
			in = normalizeYAML(c.Input)
		}
		parts = append(parts, ai.NewToolRequestPart(&ai.ToolRequest{Name: c.Name, Ref: fmt.Sprintf("mock_%d", i), Input: in}))
	}
	if len(parts) == 0 {
		parts = append(parts, ai.NewTextPart(""))
	}
	in, out := t.TokensIn, t.TokensOut
	if in == 0 {
		in = 100
	}
	if out == 0 {
		out = 20
	}
	return &ai.ModelResponse{
		Request:      req,
		FinishReason: ai.FinishReasonStop,
		Message:      ai.NewModelMessage(parts...),
		Usage:        &ai.GenerationUsage{InputTokens: int(in), OutputTokens: int(out), TotalTokens: int(in + out)},
	}, nil
}

// normalizeYAML returns a copy of v with the map[any]any values YAML can
// produce turned into JSON's map[string]any. It never changes v: the
// recordings are shared by every session replaying them at once, and the
// copy is the caller's to change.
func normalizeYAML(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, e := range t {
			m[k] = normalizeYAML(e)
		}
		return m
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, e := range t {
			m[fmt.Sprint(k)] = normalizeYAML(e)
		}
		return m
	case []any:
		s := make([]any, len(t))
		for i, e := range t {
			s[i] = normalizeYAML(e)
		}
		return s
	}
	return v
}

// hashEmbedding is the replay gateway's embedder: a bag of hashed words. It
// is deterministic and needs no model, and texts sharing words land close.
func hashEmbedding(text string) []float32 {
	const dims = 64
	v := make([]float32, dims)
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		word := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_'
		return !word
	}) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(w))
		v[h.Sum32()%dims]++
	}
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		return v
	}
	norm = math.Sqrt(norm)
	for i := range v {
		v[i] = float32(float64(v[i]) / norm)
	}
	return v
}

// recorder wraps a live gateway and writes what it answers as recordings:
// one file per session and purpose, which `make record` then reviews and
// moves under testdata/recordings.
type recorder struct {
	Gateway
	dir string

	mu   sync.Mutex
	recs map[string]*Recording // session + "/" + purpose
}

// Generate implements Gateway.
func (r *recorder) Generate(ctx context.Context, req Request) (*Response, error) {
	resp, err := r.Gateway.Generate(ctx, req)
	if err != nil {
		return nil, err
	}
	t := Turn{Text: resp.Message.Text, TokensIn: resp.TokensIn, TokensOut: resp.TokensOut}
	if req.Schema != nil {
		var v any
		if json.Unmarshal([]byte(resp.Message.Text), &v) == nil {
			t.JSON, t.Text = v, ""
		}
	}
	for _, c := range resp.Message.ToolCalls {
		var in map[string]any
		_ = json.Unmarshal(c.Input, &in)
		t.ToolCalls = append(t.ToolCalls, RecordedCall{Name: c.Name, Input: in})
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recs == nil {
		r.recs = map[string]*Recording{}
	}
	session := req.SessionID
	if session == "" {
		session = "nosession"
	}
	k := session + "/" + req.Purpose
	rec, ok := r.recs[k]
	if !ok {
		rec = &Recording{Purpose: req.Purpose}
		r.recs[k] = rec
	}
	rec.Turns = append(rec.Turns, t)
	name := strings.NewReplacer("/", "_", ":", "-").Replace(k) + ".yaml"
	b, err := yaml.Marshal([]Recording{*rec})
	if err == nil {
		dir := filepath.Join(r.dir, "recorded")
		if err = os.MkdirAll(dir, 0o755); err == nil {
			err = os.WriteFile(filepath.Join(dir, name), b, 0o644)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("models: write recording: %w", err)
	}
	return resp, nil
}
