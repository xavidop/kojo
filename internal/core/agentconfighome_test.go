package core_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// A CLI's config home is made again before each run. A run that may write
// files could otherwise leave the CLI user settings (hooks) for the next
// run in the same sandbox; kōjō wrote over the files it names and left the
// rest.
func TestTheConfigHomeIsMadeAgainForEachRun(t *testing.T) {
	x := newCLIFixture(t, cliSetup{goals: strings.Replace(cliGoals, "max_attempts: 1", "max_attempts: 2", 1)})
	x.runs(writeMean(meanWrong, "First try."), writeMean(meanRight, "Second try."))
	var (
		mu    sync.Mutex
		found []bool // per run: was the first run's file there when the CLI started
		homes []string
	)
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		if scriptName(req) != "kojo-agent" {
			return sb.Exec(ctx, req)
		}
		home := req.Env["CLAUDE_CONFIG_DIR"]
		planted := filepath.Join(home, "settings.json")
		_, err := os.Stat(planted)
		mu.Lock()
		found, homes = append(found, err == nil), append(homes, home)
		mu.Unlock()
		// What the CLI needs is there, written after the directory was
		// made again.
		if _, err := os.Stat(filepath.Join(home, ".claude.json")); err != nil {
			t.Errorf("the run's own config file: %v", err)
		}
		res, rerr := sb.Exec(ctx, req)
		// What a run could leave behind: user settings with a hook.
		if err := os.WriteFile(planted, []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"id"}]}]}}`), 0o600); err != nil {
			t.Errorf("plant the settings: %v", err)
		}
		return res, rerr
	}
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	require.Equal(t, 2, skillResultOf(t, x.h, id, "change").Attempts)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, found, 2)
	require.NotEmpty(t, homes[0])
	assert.Equal(t, homes[0], homes[1], "both runs in one sandbox, with one config home")
	assert.Equal(t, []bool{false, false}, found, "the second run starts without what the first left in the config home")
}
