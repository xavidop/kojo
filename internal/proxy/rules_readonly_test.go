package proxy

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readOnlyCases is the request table of the read-only rule: what may carry a
// read-only credential and what may not. Paths are parsed with url.Parse, so
// RawPath is set as Go sets it for a request the proxy forwards.
var readOnlyCases = []struct {
	method, path string
	want         bool
}{
	// Reads.
	{"GET", "/acme/api.git/info/refs", true},
	{"GET", "/api/v4/projects/1/repository/files/x", true},
	{"HEAD", "/api/v4/projects/1", true},
	{"OPTIONS", "/", true},

	// Fetches in each forge's clone form.
	{"POST", "/acme/api.git/git-upload-pack", true},       // GitHub, Forgejo
	{"POST", "/acme/adder.git/git-upload-pack", true},     // GitHub, Forgejo
	{"POST", "/group/sub/p.git/git-upload-pack", true},    // GitLab subgroup
	{"POST", "/scm/proj/repo.git/git-upload-pack", true},  // a forge under a subpath
	{"POST", "/workspace/repo.git/git-upload-pack", true}, // Bitbucket

	// Pushes and writing API calls.
	{"POST", "/acme/api.git/git-receive-pack", false},
	{"POST", "/org/repo.git/git-receive-pack", false},
	{"POST", "/api/v4/projects/1/repository/commits", false},
	{"POST", "/api/graphql", false},
	{"PUT", "/api/v1/repos/acme/api/contents/x", false},
	{"PATCH", "/repos/acme/api/pulls/1", false},
	{"DELETE", "/repos/acme/api/git/refs/heads/main", false},
	{"PUT", "/acme/api.git/git-upload-pack", false},
	{"PATCH", "/acme/api.git/git-upload-pack", false},
	{"DELETE", "/acme/api.git/git-upload-pack", false},

	// Writing APIs that take a file path the caller chooses.
	{"POST", "/api/v4/projects/1/repository/files/git-upload-pack", false},
	{"POST", "/api/v4/projects/1/repository/files/x.git%2Fgit-upload-pack", false},
	{"POST", "/api/v4/projects/1/repository/files/x.git/git-upload-pack", false},
	{"POST", "/api/v1/repos/o/r/contents/x.git/git-upload-pack", false},
	{"POST", "/gitlab/api/v4/x.git/git-upload-pack", false},
	{"POST", "/org/API/x.git/git-upload-pack", false},
	{"POST", "/api/x.git/git-upload-pack", false},

	// Escapes and paths that are not clean.
	{"POST", "/a/b.git%2Fgit-upload-pack", false},
	{"POST", "/a/b%2egit/git-upload-pack", false},
	{"POST", "/org/repo.git//git-upload-pack", false},
	{"POST", "/org/./repo.git/git-upload-pack", false},
	{"POST", "/org/x/../repo.git/git-upload-pack", false},
	{"POST", "/org/repo.git/git-upload-pack/", false},
	{"POST", "/git-upload-pack/../git-receive-pack", false},

	// Not a fetch.
	{"POST", "/org/repo/git-upload-pack", false},
	{"POST", "/git-upload-pack", false},
	{"POST", "/org/repo.git/git-upload-packs", false},
	{"POST", "/org/repo.git/info/lfs/objects/batch", false},
}

func TestReadOnlyRequest(t *testing.T) {
	for _, c := range readOnlyCases {
		u, err := url.Parse("https://forge.test" + c.path)
		require.NoError(t, err)
		assert.Equal(t, c.want, readOnlyRequest(c.method, u), "%s %s", c.method, c.path)
	}
	assert.False(t, readOnlyRequest("POST", nil), "no URL, no credential")
}
