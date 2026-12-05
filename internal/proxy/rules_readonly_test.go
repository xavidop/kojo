package proxy

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readOnlyCases is the request table of the read-only rule: what may carry a
// read-only credential on a host that serves git (git) and on one that
// serves only an API (api). On a git host that is git's fetch and nothing
// else: its ref discovery (GET .../info/refs?service=git-upload-pack) and
// its POST to .../git-upload-pack. Reads of the API on the same host get no
// credential, since a Maintainer's reads include CI/CD variables and runner
// tokens. Paths are parsed with url.Parse, so RawPath is set as Go sets it
// for a request the proxy forwards.
var readOnlyCases = []struct {
	method, path string
	git, api     bool
}{
	// git's ref discovery, the first request of a fetch or clone.
	{"GET", "/acme/api.git/info/refs?service=git-upload-pack", true, true},
	{"GET", "/group/sub/p.git/info/refs?service=git-upload-pack", true, true},
	{"GET", "/org/repo/info/refs?service=git-upload-pack", true, true},
	{"GET", "/acme/api/users.git/info/refs?service=git-upload-pack", true, true},
	{"GET", "/acme/api.git/info/refs", false, true},                             // the dumb protocol
	{"GET", "/acme/api.git/info/refs?service=git-receive-pack", false, true},    // a push's discovery
	{"GET", "/acme/api.git/info/refs?service=git-upload-pack&x=1", false, true}, // not git's
	{"GET", "/acme/api.git/info/refs?service=GIT-UPLOAD-PACK", false, true},
	{"HEAD", "/acme/api.git/info/refs?service=git-upload-pack", false, true},
	{"OPTIONS", "/acme/api.git/info/refs?service=git-upload-pack", false, true},
	{"POST", "/acme/api.git/info/refs?service=git-upload-pack", false, false},
	{"GET", "/info/refs?service=git-upload-pack", false, true}, // no repository
	{"GET", "/acme/api.git/info/refs/?service=git-upload-pack", false, true},
	{"GET", "/acme/api.git/INFO/refs?service=git-upload-pack", false, true},
	{"GET", "/acme/api.git/info%2Frefs?service=git-upload-pack", false, true},
	{"GET", "/acme/x/../api.git/info/refs?service=git-upload-pack", false, true},
	{"GET", "/acme//api.git/info/refs?service=git-upload-pack", false, true},
	{"GET", "/api/v4/projects/1/info/refs?service=git-upload-pack", false, true},
	{"GET", "/api/v1/repos/o/r/contents/info/refs?service=git-upload-pack", false, true},
	{"GET", "/!api/2.0/info/refs?service=git-upload-pack", false, true},

	// API reads on a git host: secrets for a Maintainer or an admin.
	{"GET", "/api/v4/projects/1/variables", false, true},          // GitLab CI/CD variables
	{"GET", "/api/v4/projects/1/variables/AWS_KEY", false, true},  //
	{"GET", "/api/v4/projects/1", false, true},                    // its body has runners_token
	{"GET", "/api/v4/groups/acme/variables", false, true},         //
	{"GET", "/api/v1/repos/o/r/actions/variables", false, true},   // Forgejo Actions variables
	{"GET", "/api/v1/repos/o/r/hooks", false, true},               // webhooks and their secrets
	{"GET", "/acme/api.git/HEAD", false, true},                    // the dumb protocol
	{"GET", "/acme/api/-/archive/main/api-main.zip", false, true}, // an archive

	// Reads.
	{"GET", "/acme/api.git/info/refs", false, true},
	{"GET", "/api/v4/projects/1/repository/files/x", false, true},
	{"HEAD", "/api/v4/projects/1", false, true},
	{"OPTIONS", "/", false, true},
	{"GET", "/acme/jwt/repo.git/info/refs", false, true},

	// Fetches in each forge's clone form, with and without ".git".
	{"POST", "/acme/api.git/git-upload-pack", true, false},       // GitHub, Forgejo
	{"POST", "/acme/adder.git/git-upload-pack", true, false},     // GitHub, Forgejo
	{"POST", "/group/sub/p.git/git-upload-pack", true, false},    // GitLab subgroup
	{"POST", "/scm/proj/repo.git/git-upload-pack", true, false},  // a forge under a subpath
	{"POST", "/workspace/repo.git/git-upload-pack", true, false}, // Bitbucket
	{"POST", "/org/repo/git-upload-pack", true, false},           // Go modules, Cargo, pip
	{"POST", "/acme/api/users.git/git-upload-pack", true, false}, // a GitLab subgroup named api
	{"POST", "/acme/api/users/git-upload-pack", true, false},
	{"POST", "/acme/api/v4.git/git-upload-pack", true, false}, // a project named v4
	{"POST", "/acme/team/2.0/git-upload-pack", true, false},   // a project named 2.0 under a group not named api
	{"POST", "/acme/2.0.git/git-upload-pack", true, false},
	{"POST", "/acme/API/repo/git-upload-pack", true, false},

	// Pushes and writing API calls.
	{"POST", "/acme/api.git/git-receive-pack", false, false},
	{"POST", "/org/repo.git/git-receive-pack", false, false},
	{"POST", "/api/v4/projects/1/repository/commits", false, false},
	{"POST", "/api/graphql", false, false},
	{"POST", "/graphql", false, false},
	{"PUT", "/api/v1/repos/acme/api/contents/x", false, false},
	{"PATCH", "/repos/acme/api/pulls/1", false, false},
	{"DELETE", "/repos/acme/api/git/refs/heads/main", false, false},
	{"PUT", "/acme/api.git/git-upload-pack", false, false},
	{"PATCH", "/acme/api.git/git-upload-pack", false, false},
	{"DELETE", "/acme/api.git/git-upload-pack", false, false},

	// API routes whose last segment is a name the caller chooses.
	{"POST", "/api/v4/projects/1/repository/files/git-upload-pack", false, false},
	{"POST", "/api/v4/projects/1/repository/files/x.git%2Fgit-upload-pack", false, false},
	{"POST", "/api/v4/projects/1/repository/files/x.git/git-upload-pack", false, false},
	{"POST", "/api/v1/repos/o/r/contents/x.git/git-upload-pack", false, false},
	{"POST", "/gitlab/api/v4/x.git/git-upload-pack", false, false},
	{"POST", "/API/V4/x/git-upload-pack", false, false},
	{"POST", "/api/v3/repos/o/r/git-upload-pack", false, false}, // GitHub Enterprise Server
	{"POST", "/api/v12/x/git-upload-pack", false, false},
	{"POST", "/api/2.0/repositories/ws/git-upload-pack", false, false}, // bitbucket.org's API: creates a repository
	{"POST", "/api/1.0/x/git-upload-pack", false, false},
	{"POST", "/api/v2.1/x/git-upload-pack", false, false},
	{"POST", "/acme/api/2.0/git-upload-pack", false, false}, // a subgroup path that looks like an API route
	{"POST", "/api/graphql/git-upload-pack", false, false},
	{"POST", "/api/forgejo/v1/x/git-upload-pack", false, false},
	{"POST", "/api/packages/o/generic/p/1/git-upload-pack", false, false},
	{"POST", "/!api/2.0/repositories/ws/git-upload-pack", false, false}, // Bitbucket's alias
	{"POST", "/!API/internal/git-upload-pack", false, false},
	{"POST", "/2.0/repositories/ws/git-upload-pack", true, false}, // api.bitbucket.org creates a repository

	// Escapes and paths that are not clean.
	{"POST", "/a/b.git%2Fgit-upload-pack", false, false},
	{"POST", "/a/b%2egit/git-upload-pack", false, false},
	{"POST", "/a/b/git-upload-p%61ck", false, false},
	{"POST", "/org/repo.git//git-upload-pack", false, false},
	{"POST", "/org/./repo.git/git-upload-pack", false, false},
	{"POST", "/org/x/../repo.git/git-upload-pack", false, false},
	{"POST", "/org/repo.git/git-upload-pack/", false, false},
	{"POST", "/git-upload-pack/../git-receive-pack", false, false},

	// Not a fetch.
	{"POST", "/git-upload-pack", false, false},
	{"POST", "/org/repo.git/git-upload-packs", false, false},
	{"POST", "/org/repo.git/xgit-upload-pack", false, false},
	{"POST", "/org/repo.git/info/lfs/objects/batch", false, false},

	// Registry token endpoints, which answer a GET with a token that can
	// push: GitLab's and Forgejo's.
	{"GET", "/jwt/auth", false, false},
	{"GET", "/jwt/auth.json", false, false},
	{"GET", "/gitlab/JWT/Auth", false, false},
	{"GET", "/jwt/%61uth", false, false},
	{"GET", "/jwt/auth/", false, false},
	{"GET", "/v2/token", false, false},
	{"HEAD", "/v2/token", false, false},
	{"GET", "/forgejo/v2/token", false, false},
	{"POST", "/x/v2/token", false, false},
	{"GET", "/jwt/authors", false, true},
	{"GET", "/v2/tokens", false, true},
	{"GET", "/v2/x/token", false, true},

	// Conan registry tokens, which upload packages: GitLab's, at the
	// instance and the project level, and Forgejo's.
	{"GET", "/api/v4/packages/conan/v1/users/authenticate", false, false},
	{"GET", "/api/v4/projects/7/packages/conan/v2/users/authenticate", false, false},
	{"GET", "/api/packages/acme/conan/v1/users/authenticate", false, false},
	{"GET", "/api/packages/acme/Conan/V1/Users/Authenticate.json", false, false},
	{"GET", "/api/v4/packages/conan/v1/users/check_credentials", false, true},
	{"GET", "/api/v4/users/authenticate", false, true},

	// Actions runner registration tokens (Forgejo, Gitea): a runner gets
	// each job's token, which can push, and the workflow's secrets.
	{"GET", "/api/v1/repos/acme/api/actions/runners/registration-token", false, false},
	{"HEAD", "/api/v1/orgs/acme/actions/runners/registration-token", false, false},
	{"GET", "/api/v1/user/actions/runners/registration-token", false, false},
	{"GET", "/api/v1/admin/runners/registration-token", false, false},
	{"GET", "/api/v1/admin/actions/runners/registration-token", false, false},
	{"GET", "/api/v1/repos/acme/api/actions/runners/registration-token/", false, false},
	{"GET", "/api/v1/repos/acme/api/actions/runners/registration%2Dtoken", false, false},
	{"GET", "/api/v1/repos/acme/api/actions/runners", false, true},
	{"GET", "/api/v1/repos/acme/api/actions/runners/7", false, true},
}

func TestReadOnlyRequest(t *testing.T) {
	for _, c := range readOnlyCases {
		u, err := url.Parse("https://forge.test" + c.path)
		require.NoError(t, err)
		assert.Equal(t, c.git, readOnlyRequest(c.method, u, true), "%s %s on a git host", c.method, c.path)
		assert.Equal(t, c.api, readOnlyRequest(c.method, u, false), "%s %s on an API host", c.method, c.path)
	}
	assert.False(t, readOnlyRequest("POST", nil, true), "no URL, no credential")
	assert.False(t, readOnlyRequest("GET", nil, true), "no URL, no credential")
}
