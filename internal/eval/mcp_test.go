package eval_test

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/mcpclient"
)

func mcpFS(caseYAML string) fstest.MapFS {
	return fstest.MapFS{
		"fixtures/triage/x/case.yaml":  {Data: []byte(caseYAML)},
		"fixtures/triage/x/repo/x.txt": {Data: []byte("x\n")},
	}
}

// A case gives MCP tools canned answers, so its dry run never reaches a
// real server.
func TestFixtureMCP(t *testing.T) {
	fsys := mcpFS(`task: triage it
mcp:
  linear:
    get_issue: { text: seeded }
    delete_issue: { text: "no such issue", error: true }
`)
	cases, err := eval.Cases(fsys, "triage")
	require.NoError(t, err)
	require.Len(t, cases, 1)
	want := map[string]map[string]mcpclient.Canned{"linear": {
		"get_issue":    {Text: "seeded"},
		"delete_issue": {Text: "no such issue", Error: true},
	}}
	assert.Equal(t, want, cases[0].MCP)

	got, err := eval.FixtureMCP(fsys)("triage/x")
	require.NoError(t, err)
	assert.Equal(t, want, got)

	plain := mcpFS("task: triage it\n")
	got, err = eval.FixtureMCP(plain)("triage/x")
	require.NoError(t, err)
	assert.Empty(t, got, "a case without mcp gives no answers")

	for _, name := range []string{"triage", "triage/x/repo", "../triage/x", "triage/missing"} {
		_, err := eval.FixtureMCP(fsys)(name)
		assert.Error(t, err, name)
	}
}

func TestFixtureMCPErrors(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"a bad server name":      {"task: t\nmcp:\n  Linear:\n    get_issue: { text: a }\n", `"Linear" is not an MCP server name`},
		"the reserved name":      {"task: t\nmcp:\n  kojo:\n    get_issue: { text: a }\n", `"kojo" is reserved`},
		"an empty tool name":     {"task: t\nmcp:\n  linear:\n    \"\": { text: a }\n", "a tool name is empty"},
		"a server with no tools": {"task: t\nmcp:\n  linear: {}\n", "linear gives no tool an answer"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := eval.Cases(mcpFS(tc.yaml), "triage")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "triage/x", "the error names the fixture")
		})
	}
}
