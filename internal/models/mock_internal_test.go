package models

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/firebase/genkit/go/ai"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// One recording serves every session replaying it at once, so building a
// reply must not change the recorded turn (run with -race).
func TestReplayLeavesTheSharedTurnAlone(t *testing.T) {
	turn := Turn{
		JSON: map[string]any{"verdict": "pass", "reasons": []any{"ok", map[any]any{"n": 1}}},
		ToolCalls: []RecordedCall{{Name: "exec", Input: map[string]any{
			"cmd": "sh tests/run.sh", "env": map[any]any{"A": "1"}, "args": []any{"-v", map[any]any{"k": "v"}},
		}}},
	}
	before, err := json.Marshal(normalizeYAML(turn.JSON))
	require.NoError(t, err)

	var wg sync.WaitGroup
	replies := make([]*ai.ModelResponse, 16)
	for i := range replies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := reply(&ai.ModelRequest{}, turn)
			assert.NoError(t, err)
			replies[i] = r
		}()
	}
	wg.Wait()

	for _, r := range replies {
		require.NotNil(t, r)
		assert.JSONEq(t, string(before), r.Message.Content[0].Text)
	}
	assert.IsType(t, map[any]any{}, turn.ToolCalls[0].Input["env"], "the recording keeps its own values")

	// A caller that changes a reply's tool input does not change the recording.
	in := replies[0].Message.Content[1].ToolRequest.Input.(map[string]any)
	in["cmd"] = "changed"
	assert.Equal(t, "sh tests/run.sh", turn.ToolCalls[0].Input["cmd"])
}
