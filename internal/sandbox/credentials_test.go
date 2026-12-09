package sandbox

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestCredentialUseNames(t *testing.T) {
	assert.Equal(t, UseKit, CredentialUse(0), "a reference nobody marked is a kit's")
	for use, want := range map[CredentialUse]string{
		UseKit:        "a kit",
		UseEngine:     "an engine",
		UsePlugin:     "a plugin",
		UseCommandEnv: "a command server's env",
		UseURLServer:  "a url server",
	} {
		assert.Equal(t, want, use.String())
	}
}

// A kit's file cannot say who names a credential: the use, like the
// header, lives in memory only.
func TestCredentialUseIsNotEncoded(t *testing.T) {
	ref := CredentialRef{Name: "k", Hosts: []string{"h.example"}, Use: UseURLServer}
	raw, err := json.Marshal(ref)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "use")
	var back CredentialRef
	require.NoError(t, json.Unmarshal([]byte(`{"name":"k","hosts":["h.example"],"use":4,"Use":4}`), &back))
	assert.Equal(t, UseKit, back.Use)
	require.NoError(t, yaml.Unmarshal([]byte("name: k\nuse: 4\n"), &back))
	assert.Equal(t, UseKit, back.Use)
}
