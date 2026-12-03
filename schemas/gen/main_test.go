package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/schemas/examples"
)

// committedPage is the reference page of the docs site, from the repository
// root.
const committedPage = "site/src/pages/docs/config-reference.md"

// TestReferencePageShowsTheTestedExamples generates the reference page and
// checks that what a reader sees is what schemas/examples tests: every
// example file is on the page as it is, and the committed page is the
// generated one.
func TestReferencePageShowsTheTestedExamples(t *testing.T) {
	t.Chdir(filepath.Join("..", "..")) // the generator reads Go comments from the repository root
	dir := t.TempDir()
	page := filepath.Join(dir, "config-reference.md")
	require.NoError(t, run(filepath.Join(dir, "schemas"), page))
	raw, err := os.ReadFile(page)
	require.NoError(t, err)
	got := string(raw)

	deployments, err := examples.Deployments()
	require.NoError(t, err)
	require.NotEmpty(t, deployments)
	for _, e := range deployments {
		assert.Contains(t, got, "### "+e.Title+"\n\n"+e.Caption+"\n\n```yaml\n"+e.YAML+"```\n", e.File)
	}
	sections, err := examples.Sections()
	require.NoError(t, err)
	require.NotEmpty(t, sections)
	for key, list := range sections {
		assert.Contains(t, got, "### `"+key+"`\n", "the page has the section %s", key)
		for _, e := range list {
			assert.Contains(t, got, e.Caption+"\n\n```yaml\n"+e.YAML+"```\n", e.File)
		}
	}

	committed, err := os.ReadFile(committedPage)
	require.NoError(t, err)
	assert.Equal(t, string(committed), got, "%s is stale: run make schema", committedPage)
}
