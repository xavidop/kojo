package config_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

func TestFollowUpValidates(t *testing.T) {
	repos := func(followUp string) []byte {
		return fmt.Appendf(nil, `{"repos":{"github/acme/api":{"enabled":true,"follow_up":%s}}}`, followUp)
	}

	v, err := config.DecodeObject(config.ObjRepos, repos(`{"checks":true,"max_rounds":5}`))
	require.NoError(t, err)
	e := v.(config.Repos).Repos["github/acme/api"]
	assert.Equal(t, config.PRFollowUp{Checks: true, MaxRounds: 5}, e.FollowUps())
	assert.Equal(t, 5, e.FollowUps().Rounds())

	v, err = config.DecodeObject(config.ObjRepos, []byte(`{"repos":{"github/acme/api":{"enabled":true}}}`))
	require.NoError(t, err)
	e = v.(config.Repos).Repos["github/acme/api"]
	assert.Equal(t, config.PRFollowUp{}, e.FollowUps(), "no setting: checks off")
	assert.Equal(t, config.DefaultMaxRounds, e.FollowUps().Rounds())
	b, err := json.Marshal(v)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "follow_up", "an entry without the setting is written without it")

	for name, c := range map[string]struct{ value, want string }{
		"negative":      {`{"max_rounds":-1}`, "follow_up.max_rounds is -1"},
		"too many":      {`{"max_rounds":21}`, "1 to 20"},
		"unknown field": {`{"mentions":false}`, "mentions"},
		"not an object": {`true`, "follow_up"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.DecodeObject(config.ObjRepos, repos(c.value))
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}
}
