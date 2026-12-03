package cli_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
)

func TestSetupTeamsWritesTheAppPackage(t *testing.T) {
	const appID = "c9e8c047-2a74-40a2-b28a-b162d5f5327c"
	out := filepath.Join(t.TempDir(), "kojo-teams.zip")

	code, stdout, errOut := run(t, "setup", "teams", "--app-id", appID, "--public-url", "https://kojo.example.com/",
		"--tenant-id", "72f988bf-86f1-41af-91ab-2d7cd011db47", "--name", "Factory", "-o", out)

	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Empty(t, stdout)
	// The steps that remain, with the values that were given.
	assert.Contains(t, errOut, "wrote "+out)
	assert.Contains(t, errOut, "Messaging endpoint: https://kojo.example.com/teams/messages")
	assert.Contains(t, errOut, "app_id: "+appID)
	assert.Contains(t, errOut, "app_password: ${TEAMS_APP_PASSWORD}")
	assert.Contains(t, errOut, "tenant_id: 72f988bf-86f1-41af-91ab-2d7cd011db47")
	assert.Contains(t, errOut, "Upload a custom app")

	pkg, err := os.ReadFile(out)
	require.NoError(t, err)
	zr, err := zip.NewReader(bytes.NewReader(pkg), int64(len(pkg)))
	require.NoError(t, err)
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
		if f.Name != "manifest.json" {
			continue
		}
		rc, err := f.Open()
		require.NoError(t, err)
		raw, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		var m struct {
			ID   string
			Name struct{ Short string }
			Bots []struct{ BotID string }
		}
		require.NoError(t, json.Unmarshal(raw, &m))
		assert.Equal(t, appID, m.ID)
		assert.Equal(t, "Factory", m.Name.Short)
		require.Len(t, m.Bots, 1)
		assert.Equal(t, appID, m.Bots[0].BotID)
	}
	assert.Equal(t, map[string]bool{"manifest.json": true, "color.png": true, "outline.png": true}, names)

	// To stdout, for a pipe.
	code, stdout, errOut = run(t, "setup", "teams", "--app-id", appID, "--public-url", "https://kojo.example.com", "-o", "-")
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "PK", stdout[:2], "a zip")
	assert.Contains(t, errOut, "tenant_id: ${TEAMS_TENANT_ID}", "without --tenant-id the block refers to the environment")
}

func TestSetupTeamsNeedsItsFlags(t *testing.T) {
	out := filepath.Join(t.TempDir(), "kojo-teams.zip")
	for name, args := range map[string][]string{
		"no app ID":            {"--public-url", "https://kojo.example.com"},
		"no public URL":        {"--app-id", "c9e8c047-2a74-40a2-b28a-b162d5f5327c"},
		"an app ID of words":   {"--app-id", "my-bot", "--public-url", "https://kojo.example.com"},
		"a plain HTTP URL":     {"--app-id", "c9e8c047-2a74-40a2-b28a-b162d5f5327c", "--public-url", "http://kojo.example.com"},
		"an argument too many": {"--app-id", "c9e8c047-2a74-40a2-b28a-b162d5f5327c", "--public-url", "https://kojo.example.com", "extra"},
	} {
		code, _, errOut := run(t, append([]string{"setup", "teams", "-o", out}, args...)...)
		assert.Equal(t, cli.ExitUsage, code, name)
		assert.NotEmpty(t, errOut, name)
		assert.NoFileExists(t, out, name)
	}
}
