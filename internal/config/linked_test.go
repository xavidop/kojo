package config_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

func TestLinkedRepositoriesValidate(t *testing.T) {
	repos := func(linked string) []byte {
		return fmt.Appendf(nil, `{"repos":{"github/acme/api":{"enabled":true,"linked":%s}}}`, linked)
	}

	v, err := config.DecodeObject(config.ObjRepos, repos(`["github/acme/web","gitlab/acme/sdk-go"]`))
	require.NoError(t, err)
	assert.Equal(t, []string{"github/acme/web", "gitlab/acme/sdk-go"}, v.(config.Repos).Repos["github/acme/api"].Linked)

	for name, c := range map[string]struct{ linked, want string }{
		"not a repository":      {`["acme/web"]`, "is not forge/owner/name"},
		"a path that climbs":    {`["github/acme/../web"]`, "is not forge/owner/name"},
		"a dot directory":       {`["github/acme/.git"]`, "is not forge/owner/name"},
		"an option":             {`["github/acme/-web"]`, "is not forge/owner/name"},
		"itself":                {`["github/acme/api"]`, "cannot be linked to itself"},
		"twice":                 {`["github/acme/web","github/acme/web"]`, "is linked twice"},
		"one directory for two": {`["github/acme/web","gitlab/other/Web"]`, "would both be cloned at .kojo/linked/Web"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.DecodeObject(config.ObjRepos, repos(c.linked))
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}

	many := `["github/a/r0","github/a/r1","github/a/r2","github/a/r3","github/a/r4","github/a/r5","github/a/r6","github/a/r7","github/a/r8"]`
	_, err = config.DecodeObject(config.ObjRepos, repos(many))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at most 8")
}

func TestLinkedName(t *testing.T) {
	assert.Equal(t, "web", config.LinkedName("github/acme/web"))
	assert.Equal(t, "sdk.go", config.LinkedName("gitlab/acme/group/sdk.go"))
	assert.True(t, config.ValidLinkedRepo("gitlab/acme/group/sdk.go"))
	assert.False(t, config.ValidLinkedRepo("github/acme"))
}
