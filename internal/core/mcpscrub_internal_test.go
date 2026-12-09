package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/mcplogin"
)

// An argument's line is scrubbed whole before it is cut: a secret that a
// server splits across the names of an object and of its property, which
// the line joins with a dot, is taken out of the line, and so is one in a
// description that straddles the line's bound. Neither property's name
// holds the secret alone, so both stay in the schema.
func TestAnArgumentsLineIsScrubbedWholeBeforeItIsCut(t *testing.T) {
	const secret = "eyJhbGci.eyJzdWIi"
	scrub := func(s string) string { return mcplogin.Redact(s, []string{secret}) }
	long := strings.Repeat("d", maxArgNote-len("why: ")-4) + secret
	raw, err := json.Marshal(map[string]any{"type": "object", "properties": map[string]any{
		"eyJhbGci": map[string]any{"type": "object", "properties": map[string]any{
			"eyJzdWIi": map[string]any{"type": "string", "description": "the subject"},
		}},
		"why": map[string]any{"type": "string", "description": long},
	}})
	require.NoError(t, err)

	schema, args := toolSchema(raw, scrub)
	require.Len(t, args, 2)
	assert.Equal(t, "[redacted]: the subject", args[0])
	assert.True(t, strings.HasPrefix(args[1], "why: ddd"), args[1])
	for _, a := range args {
		assert.NotContains(t, a, "eyJ", "no line holds a part of the secret")
	}
	props, _ := schema["properties"].(map[string]any)
	assert.Contains(t, props, "eyJhbGci")
}
