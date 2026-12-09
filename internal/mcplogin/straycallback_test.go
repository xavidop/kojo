package mcplogin

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// A callback that is not the attempt's own (a state that is not the
// cookie's, another admin, nobody signed in) leaves the attempt as it is
// and says so (KeepFlow), so the dashboard keeps the flow's cookie and the
// attempt's own callback still connects. A callback with the cookie's own
// state, or one past the attempt's time, ends it.
func TestAStrayCallbackKeepsTheFlow(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{"a state that is not the cookie's", ResultState},
		{"another admin", ResultOtherAdmin},
		{"nobody signed in", ResultOtherAdmin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			s := e.begin(t)
			q := e.approve(t, s)
			stray, who := url.Values{}, ana
			for k, v := range q {
				stray[k] = append([]string(nil), v...)
			}
			switch tc.name {
			case "a state that is not the cookie's":
				stray.Set("state", "x")
			case "another admin":
				who = Person{Subject: "sub-bob", Actor: "bob@acme.test", Label: "bob@acme.test"}
			case "nobody signed in":
				who = Person{}
			}
			got := e.finish(s, stray, who)
			assert.Equal(t, Finished{Scope: store.ScopeOrg, Server: "tracker", Result: tc.want, KeepFlow: true}, got)

			require.Equal(t, Finished{Scope: store.ScopeOrg, Server: "tracker", Result: ResultConnected}, e.finish(s, q, ana),
				"the attempt's own callback still connects")
			again := e.finish(s, q, ana)
			assert.Equal(t, ResultState, again.Result)
			assert.False(t, again.KeepFlow, "the cookie's own state, used up, ends the flow")
		})
	}
}
