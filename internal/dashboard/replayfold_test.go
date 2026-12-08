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

// "Expand all" used to unfold steps that have steps inside and do nothing
// else, and "Collapse all" used to fold them and close the open details: on
// a trace whose steps have nothing inside, or with a filter on (which shows
// the trace flat), neither button did anything a person could see. Expand
// all now also opens the input and output of every step shown, and Collapse
// all closes them, so the two undo each other on any trace.
func TestExpandAllOpensEveryStepShown(t *testing.T) {
	src, err := os.ReadFile("web/js/components/replay.js")
	require.NoError(t, err)
	replay := string(src)
	assert.True(t, strings.Contains(replay, "expandAll(state, "), "the Expand all button calls expandAll")
	assert.True(t, strings.Contains(replay, "collapseAll(state, "), "the Collapse all button calls collapseAll")

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: fold.js is not run")
	}
	script := `import { expandAll, collapseAll, OPEN_ALL_LIMIT } from './components/fold.js';
const show = (s) => ({ collapsed: [...s.collapsed].sort(), open: [...s.open].sort() });
const out = {};

// A flat trace: nothing to unfold, every step's detail opens.
let s = { collapsed: new Set(), open: new Set() };
expandAll(s, ['a', 'b', 'c']);
out.flat = show(s);

// A folded tree with one detail open: everything unfolds, every step shown opens.
s = { collapsed: new Set(['a', 'b']), open: new Set(['c']) };
expandAll(s, ['a', 'b', 'c', 'd']);
out.tree = show(s);

// With a filter on, only the steps that match are shown: those open.
s = { collapsed: new Set(['a']), open: new Set() };
expandAll(s, ['c']);
out.filtered = show(s);

// A long trace unfolds, and its details stay as they were.
s = { collapsed: new Set(['a']), open: new Set(['x']) };
expandAll(s, Array.from({ length: OPEN_ALL_LIMIT + 1 }, (_, i) => 's' + i));
out.long = show(s);

// Collapse all folds every step with steps inside and closes every detail.
s = { collapsed: new Set(), open: new Set(['a', 'c']) };
collapseAll(s, ['a', 'b']);
out.collapsed = show(s);

out.limit = OPEN_ALL_LIMIT;
console.log(JSON.stringify(out));`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "web/js"
	raw, err := cmd.CombinedOutput()
	require.NoError(t, err, string(raw))
	type sets struct {
		Collapsed []string `json:"collapsed"`
		Open      []string `json:"open"`
	}
	var got struct {
		Flat, Tree, Filtered, Long, Collapsed sets
		Limit                                 int
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &got), string(raw))
	assert.Equal(t, sets{Collapsed: []string{}, Open: []string{"a", "b", "c"}}, got.Flat)
	assert.Equal(t, sets{Collapsed: []string{}, Open: []string{"a", "b", "c", "d"}}, got.Tree)
	assert.Equal(t, sets{Collapsed: []string{}, Open: []string{"c"}}, got.Filtered)
	assert.Equal(t, sets{Collapsed: []string{}, Open: []string{"x"}}, got.Long)
	assert.Equal(t, sets{Collapsed: []string{"a", "b"}, Open: []string{}}, got.Collapsed)
	assert.Equal(t, 250, got.Limit)
}
