package dashboard_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A coding-agent CLI's turn is priced on three counts: input, output, and
// the input its provider read from its cache, which is not part of the
// input count. The replay names all three beside the cost, for a turn
// (the step's input holds tokens_cached) and for the run (its output
// does); "N in, M out" alone sat beside a cost that mostly came from
// the third.
func TestTheReplayNamesCachedTokens(t *testing.T) {
	src, err := os.ReadFile("web/js/components/replay.js")
	require.NoError(t, err)
	replay := string(src)
	assert.True(t, strings.Contains(replay, "tokenCounts(s.tokens_in, s.tokens_out, inp.tokens_cached)"), "a turn's tokens")
	assert.True(t, strings.Contains(replay, "tokenCounts(out.tokens_in, out.tokens_out, out.tokens_cached)"), "a run's tokens")
	assert.False(t, strings.Contains(replay, " in, ${tokens("), "no token text is built without the cached count")

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: format.js's tokenCounts is not run")
	}
	script := `import { tokenCounts } from './format.js';
console.log(JSON.stringify([
  tokenCounts(1200, 300, 0),
  tokenCounts(1200, 300, undefined),
  tokenCounts(1200, 300, 45000),
  tokenCounts(0, 0, 2500000),
  tokenCounts(undefined, undefined, undefined),
  tokenCounts(5, 7, '9'),
]));`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "web/js"
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	var got []string
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(string(out))), &got), string(out))
	assert.Equal(t, []string{
		"1.2k in, 300 out",
		"1.2k in, 300 out",
		"1.2k in, 300 out, 45k cached",
		"0 in, 0 out, 2.50M cached",
		"0 in, 0 out",
		"5 in, 7 out", // a count that is not a number is not shown
	}, got)
}
