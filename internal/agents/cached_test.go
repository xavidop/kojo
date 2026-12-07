package agents

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The core prices a turn's TokensCached at the engine's cached rate, on top
// of TokensIn at the input rate. So for every adapter TokensCached is the
// input the provider read from its cache, and TokensIn does not hold it,
// however the CLI reports the two. Each line below is one model call of 100
// uncached input tokens, 3,000 read from the cache and 7 output tokens, in
// the CLI's own words; Claude Code and Grok also write 20 tokens to the
// cache, which the provider charges as input and more.
func TestCachedTokensAreApartFromInputInEveryAdapter(t *testing.T) {
	cases := map[string]struct {
		stream string
		in     int64
	}{
		// input_tokens leaves out both cache counts.
		"claude-code": {in: 120, stream: `{"type":"assistant","message":{"id":"m1","model":"claude-haiku-5-5","content":[{"type":"text","text":"hi"}],` +
			`"usage":{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":3000,"output_tokens":7}}}`},
		// OpenAI counts the cached tokens inside input_tokens.
		"codex": {in: 100, stream: `{"type":"turn.completed","usage":{"input_tokens":3100,"cached_input_tokens":3000,"output_tokens":7}}`},
		"grok": {in: 120, stream: `{"type":"text","data":"hi"}` + "\n" +
			`{"type":"usage","messageId":"resp_1","stopReason":"end_turn","usage":{"input_tokens":100,"output_tokens":7,"cache_read_input_tokens":3000,"cache_creation_input_tokens":20}}`},
		// total_tokens is input + output: the cache is in neither.
		"agy": {in: 100, stream: `{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"DONE","step_type":"agent_response",` +
			`"usage":{"input_tokens":100,"output_tokens":7,"thinking_tokens":0,"cache_read_tokens":3000,"total_tokens":107}}}`},
	}
	require.ElementsMatch(t, Names(), []string{"claude-code", "codex", "grok", "agy"}, "an adapter without a case")
	for name, c := range cases {
		a, ok := Get(name)
		require.True(t, ok, name)
		var in, out, cached int64
		require.NoError(t, ReadEvents(strings.NewReader(c.stream+"\n"), a, func(e Event) {
			if e.Kind == Turn {
				in, out, cached = in+e.TokensIn, out+e.TokensOut, cached+e.TokensCached
			}
		}), name)
		assert.Equal(t, c.in, in, "%s: input without the cache reads", name)
		assert.Equal(t, int64(3000), cached, "%s: the cache reads", name)
		assert.Equal(t, int64(7), out, name)
	}
}
