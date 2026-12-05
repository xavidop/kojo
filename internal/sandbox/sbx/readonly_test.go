package sbx

import (
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

func TestReadOnlyHosts(t *testing.T) {
	got := readOnlyHosts([]sandbox.HostCredential{
		{Host: "gitlab.example", ReadOnly: true, GitFetch: true, Header: "Authorization"},
		{Host: "gitlab.example", ReadOnly: true, Header: "PRIVATE-TOKEN"},
		{Host: "api.github.com", ReadOnly: true},
		{Host: "github.com", ReadOnly: true, GitFetch: true},
		{Host: "registry.npmjs.org"},
		{Host: "uploads.example", GitFetch: true},
	})
	assert.Equal(t, []readOnlyHost{
		{Host: "api.github.com"},
		{Host: "github.com", GitFetch: true},
		{Host: "gitlab.example", GitFetch: true},
	}, got, "sorted; a host serves git when a read-only credential on it says so; a credential that may write adds no host")
}

// sbxGlob matches path against an sbx HTTP rule path the way sbx v0.55.0 was
// measured to (see assumptions.go): case-insensitive; a "**" segment is zero
// or more whole segments; "*" is any run of characters without "/"; "[!xy]"
// is one character not in the set, and that character can be "/" unless the
// set holds it. sbx refuses "?" in a rule path, so it has no meaning here.
func sbxGlob(pattern, path string) bool {
	return globMatch(strings.ToLower(pattern), strings.ToLower(path))
}

func globMatch(p, s string) bool {
	switch {
	case p == "":
		return s == ""
	case p == "/**":
		return s == "" || strings.HasPrefix(s, "/")
	case strings.HasPrefix(p, "/**/"):
		rest := p[len("/**"):]
		if globMatch(rest, s) {
			return true
		}
		if !strings.HasPrefix(s, "/") {
			return false
		}
		for i := 1; i < len(s); i++ {
			if s[i] == '/' && globMatch(rest, s[i:]) {
				return true
			}
		}
		return false
	case p[0] == '*':
		for k := 0; k <= len(s); k++ {
			if k > 0 && s[k-1] == '/' {
				break
			}
			if globMatch(p[1:], s[k:]) {
				return true
			}
		}
		return false
	case p[0] == '[':
		end := strings.IndexByte(p, ']')
		if end < 0 || s == "" {
			return false
		}
		set, negated := strings.CutPrefix(p[1:end], "!")
		if strings.ContainsRune(set, rune(s[0])) == negated {
			return false
		}
		return globMatch(p[end+1:], s[1:])
	default:
		return s != "" && p[0] == s[0] && globMatch(p[1:], s[1:])
	}
}

// sbxPath is the path sbx v0.55.0 matches its rules against, as measured
// (see assumptions.go): the query left out, percent-escapes decoded, then
// empty and "." segments and a trailing slash dropped. A path with a ".."
// segment is refused before any rule (refused true).
func sbxPath(raw string) (p string, refused bool) {
	raw, _, _ = strings.Cut(raw, "?")
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "", true
	}
	if slices.Contains(strings.Split(decoded, "/"), "..") {
		return "", true
	}
	return path.Clean("/" + decoded), false
}

// blockedOnSBX reports which of rules a request meets on sbx, after sbx
// has normalised its path.
func blockedOnSBX(rules []httpRule, method, raw string) []int {
	p, refused := sbxPath(raw)
	if refused {
		return nil
	}
	var hit []int
	for i, r := range rules {
		pattern := r.Path
		if pattern == "" {
			pattern = "/**"
		}
		if slices.Contains(r.Methods, method) && sbxGlob(pattern, p) {
			hit = append(hit, i)
		}
	}
	return hit
}

// throughSBX reports whether a request gets past sbx's proxy with the
// credential, on a host that serves git (gitFetch) or only an API.
func throughSBX(gitFetch bool, method, raw string) bool {
	if _, refused := sbxPath(raw); refused {
		return false
	}
	return len(blockedOnSBX(readOnlyRules(gitFetch), method, raw)) == 0
}

func TestSBXGlob(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"/**", "/", true},
		{"/**", "/a/b", true},
		{"/**/api/**", "/api", true},
		{"/**/api/**", "/x/API/v4", true},
		{"/**/api/**", "/x/api.git/y", false},
		{"/**/api/v4/**", "/api/v4", true},
		{"/**/api/v4/**", "/api/v4.git/x", false},
		{"/**/!api/**", "/!api/2.0", true},
		{"/a/*", "/a/b", true},
		{"/a/*", "/a/b/c", false},
		{"/[!a]", "/b", true},
		{"/[!a]", "/a", false},
		{"/x[!a]y", "/x/y", true}, // a class without "/" crosses segments
		{"/x[!/a]y", "/x/y", false},
		{"/**/b", "/b", true},
		{"/**/b", "/a/c/b", true},
		{"/**/b", "/a/cb", false},
		{"/**/jwt/auth.*", "/jwt/auth.json", true},
		{"/**/jwt/auth.*", "/jwt/auth", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, sbxGlob(c.pattern, c.path), "%s ~ %s", c.pattern, c.path)
	}
}

func TestSBXPath(t *testing.T) {
	for raw, want := range map[string]string{
		"/post/":                                 "/post",
		"/post//":                                "/post",
		"//api/x":                                "/api/x",
		"/post/./x":                              "/post/x",
		"/%61pi/v4/x":                            "/api/v4/x",
		"/a/b.git%2Fgit-u":                       "/a/b.git/git-u",
		"/org/repo.git/info/":                    "/org/repo.git/info",
		"/o/r/info/refs?service=git-upload-pack": "/o/r/info/refs",
	} {
		got, refused := sbxPath(raw)
		assert.False(t, refused, raw)
		assert.Equal(t, want, got, raw)
	}
	for _, raw := range []string{"/a/../b", "/..", "/a/b/.."} {
		_, refused := sbxPath(raw)
		assert.True(t, refused, raw)
	}
}

// readOnlySamples holds, for each rule of readOnlyRules(true) in order, a
// request that only that rule blocks. The live test sends each of them
// through a real sbx, so every rule is checked against sbx's own matching.
var readOnlySamples = []struct{ method, path string }{
	{"PUT", "/put"},                           // HEAD, OPTIONS and the writing methods
	{"POST", "/api/v1/git-upload-pack"},       // Forgejo's and Gitea's API
	{"POST", "/api/v3/git-upload-pack"},       // GitHub Enterprise Server's
	{"POST", "/api/v4/git-upload-pack"},       // GitLab's
	{"POST", "/api/1.0/git-upload-pack"},      // Bitbucket's on bitbucket.org
	{"POST", "/api/2.0/git-upload-pack"},      //
	{"POST", "/api/graphql/git-upload-pack"},  // GraphQL
	{"POST", "/api/forgejo/git-upload-pack"},  // Forgejo's own
	{"POST", "/api/packages/git-upload-pack"}, // package registries
	{"POST", "/!api/git-upload-pack"},         // Bitbucket's alias
	{"POST", "/git-upload-pack"},              // fetch with nothing before it
	{"POST", "/x/xit-upload-pack"},            // last segment: 1st character
	{"POST", "/x/gxt-upload-pack"},            // 2nd
	{"POST", "/x/gix-upload-pack"},            // 3rd
	{"POST", "/x/gitxupload-pack"},            // 4th
	{"POST", "/x/git-receive-pack"},           // 5th
	{"POST", "/x/g"},                          // short last segments
	{"POST", "/x/gi"},
	{"POST", "/x/git"},
	{"POST", "/x/git-"},
	{"GET", "/refs"},         // one segment
	{"GET", "/info/refs"},    // ref discovery with nothing before it
	{"GET", "/x/info/xefs"},  // last segment: 1st character
	{"GET", "/x/info/rxfs"},  // 2nd
	{"GET", "/x/info/rexs"},  // 3rd
	{"GET", "/x/info/refx"},  // 4th
	{"GET", "/x/info/r"},     // short last segments
	{"GET", "/x/info/re"},    //
	{"GET", "/x/info/ref"},   //
	{"GET", "/x/info/refsx"}, // a longer one
	{"GET", "/x/xnfo/refs"},  // the segment before it: 1st character
	{"GET", "/x/ixfo/refs"},  // 2nd
	{"GET", "/x/inxo/refs"},  // 3rd
	{"GET", "/x/infx/refs"},  // 4th
	{"GET", "/x/i/refs"},     // short ones
	{"GET", "/x/in/refs"},    //
	{"GET", "/x/inf/refs"},   //
	{"GET", "/x/infox/refs"}, // a longer one
}

func TestReadOnlyRulesEachBlockTheirSample(t *testing.T) {
	rules := readOnlyRules(true)
	require.Len(t, readOnlySamples, len(rules))
	for i, s := range readOnlySamples {
		assert.Equal(t, []int{i}, blockedOnSBX(rules, s.method, s.path), "%s %s should meet rule %d (%v) and no other", s.method, s.path, i, rules[i])
	}
	api := readOnlyRules(false)
	require.Len(t, api, 1)
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		assert.Equal(t, []int{0}, blockedOnSBX(api, m, "/x/git-upload-pack"), m)
	}
}

// TestReadOnlyRulesMatchTheProxyRule holds sbx's rules to kojo-proxy's
// (internal/proxy readOnlyRequest): what kojo-proxy gives the credential to
// gets through, what it sends without the credential or refuses is blocked,
// except the listed differences, none of which is a writing endpoint or
// hands out a secret on any forge.
func TestReadOnlyRulesMatchTheProxyRule(t *testing.T) {
	// kojo-proxy gives these the credential on a git host: git's fetch.
	for _, c := range []struct{ method, path string }{
		{"GET", "/acme/api.git/info/refs?service=git-upload-pack"},
		{"GET", "/group/sub/p.git/info/refs?service=git-upload-pack"},
		{"GET", "/org/repo/info/refs?service=git-upload-pack"},
		{"GET", "/acme/api/users.git/info/refs?service=git-upload-pack"}, // a GitLab subgroup named api
		{"POST", "/acme/api.git/git-upload-pack"},                        // GitHub, Forgejo
		{"POST", "/acme/adder.git/git-upload-pack"},                      // GitHub, Forgejo
		{"POST", "/group/sub/p.git/git-upload-pack"},                     // GitLab subgroup
		{"POST", "/scm/proj/repo.git/git-upload-pack"},                   // a forge under a subpath
		{"POST", "/workspace/repo.git/git-upload-pack"},                  // Bitbucket
		{"POST", "/org/repo/git-upload-pack"},                            // Go modules, Cargo, pip
		{"POST", "/acme/api/users.git/git-upload-pack"},                  // a GitLab subgroup named api
		{"POST", "/acme/api/users/git-upload-pack"},
		{"POST", "/acme/api/v4.git/git-upload-pack"},
		{"POST", "/acme/team/2.0/git-upload-pack"},       // a project named 2.0 under a group not named api
		{"POST", "/2.0/repositories/ws/git-upload-pack"}, // a repository path on bitbucket.org
	} {
		assert.True(t, throughSBX(true, c.method, c.path), "%s %s gets through", c.method, c.path)
	}

	// kojo-proxy sends these without the credential, or refuses them, on a
	// git host, and sbx blocks them, as sent or once it has decoded and
	// cleaned the path.
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v4/projects/1/variables"},          // GitLab CI/CD variables
		{"GET", "/api/v4/projects/1/variables/AWS_KEY"},  //
		{"GET", "/api/v4/projects/1"},                    // its body has runners_token
		{"GET", "/api/v4/groups/acme/variables"},         //
		{"GET", "/api/v1/repos/o/r/actions/variables"},   // Forgejo Actions variables
		{"GET", "/api/v1/repos/o/r/hooks"},               // webhooks and their secrets
		{"GET", "/api/graphql?query=x"},                  //
		{"GET", "/api/v4/projects/1/repository/files/x"}, //
		{"GET", "/acme/api.git/HEAD"},                    // the dumb protocol
		{"GET", "/acme/api/-/archive/main/api-main.zip"}, // an archive
		{"GET", "/acme/api/-/raw/main/README.md"},        // a raw file
		{"GET", "/get"}, //
		{"GET", "/info/refs?service=git-upload-pack"},                   // no repository
		{"GET", "/api/v4/projects/1/info/refs?service=git-upload-pack"}, // under an API route
		{"GET", "/api/v1/repos/o/r/contents/info/refs?service=git-upload-pack"},
		{"GET", "/!api/2.0/info/refs?service=git-upload-pack"},
		{"GET", "/acme/api.git/info/lfs/objects/x"},
		{"HEAD", "/api/v4/projects/1"},
		{"HEAD", "/acme/api.git/info/refs?service=git-upload-pack"},
		{"OPTIONS", "/"},
		{"OPTIONS", "/acme/api.git/info/refs?service=git-upload-pack"},
		{"POST", "/acme/api.git/info/refs?service=git-upload-pack"},
		{"POST", "/acme/api.git/git-receive-pack"},
		{"POST", "/org/repo.git/git-receive-pack"},
		{"POST", "/api/v4/projects/1/repository/commits"},
		{"POST", "/api/graphql"},
		{"POST", "/graphql"},
		{"POST", "/post"},
		{"POST", "/post/"},
		{"PUT", "/api/v1/repos/acme/api/contents/x"},
		{"PATCH", "/repos/acme/api/pulls/1"},
		{"DELETE", "/repos/acme/api/git/refs/heads/main"},
		{"PUT", "/acme/api.git/git-upload-pack"},
		{"PATCH", "/acme/api.git/git-upload-pack"},
		{"DELETE", "/acme/api.git/git-upload-pack"},
		{"POST", "/api/v4/projects/1/repository/files/git-upload-pack"},
		{"POST", "/api/v4/projects/1/repository/files/x.git/git-upload-pack"},
		{"POST", "/api/v4/projects/1/repository/files/x.git%2Fgit-upload-pack"},
		{"POST", "/api/v1/repos/o/r/contents/x.git/git-upload-pack"},
		{"POST", "/api/v1/repos/o/r/contents/x%2egit/git-upload-pack"},
		{"POST", "/gitlab/api/v4/x.git/git-upload-pack"},
		{"POST", "/API/V4/x/git-upload-pack"},
		{"POST", "/%61pi/v4/x/git-upload-pack"},
		{"POST", "/api//v4/x/git-upload-pack"},
		{"POST", "/api/./v4/x/git-upload-pack"},
		{"POST", "/api/v3/repos/o/r/git-upload-pack"},
		{"POST", "/api/graphql/git-upload-pack"},
		{"POST", "/api/forgejo/v1/x/git-upload-pack"},
		{"POST", "/api/packages/o/generic/p/1/git-upload-pack"},
		{"POST", "/!api/2.0/repositories/ws/git-upload-pack"},
		{"POST", "/api/2.0/repositories/ws/git-upload-pack"},
		{"POST", "/acme/api/2.0/git-upload-pack"},
		{"POST", "/!API/internal/git-upload-pack"},
		{"POST", "/git-upload-pack"},
		{"POST", "/org/repo.git/xgit-upload-pack"},
		{"POST", "/org/repo.git/info/lfs/objects/batch"},
		{"POST", "/x/v2/token"},
		{"GET", "/jwt/auth"},
		{"GET", "/jwt/auth.json"},
		{"GET", "/jwt/authors"},
		{"GET", "/gitlab/JWT/Auth"},
		{"GET", "/jwt/%61uth"},
		{"GET", "/jwt/auth/"},
		{"GET", "/v2/token"},
		{"GET", "/forgejo/v2/token"},
		{"HEAD", "/jwt/auth"},
	} {
		assert.False(t, throughSBX(true, c.method, c.path), "%s %s is blocked", c.method, c.path)
	}

	// sbx refuses a path with a ".." segment before any rule.
	for _, p := range []string{"/org/x/../repo.git/git-upload-pack", "/git-upload-pack/../git-receive-pack", "/a/../get", "/acme/x/../api.git/info/refs"} {
		_, refused := sbxPath(p)
		assert.True(t, refused, p)
		assert.False(t, throughSBX(true, "GET", p), p)
	}

	// On an API-only host only reads get through, as on kojo-proxy.
	for _, m := range []string{"GET", "HEAD", "OPTIONS"} {
		assert.True(t, throughSBX(false, m, "/2.0/repositories/ws/repo"), m)
	}
	for _, c := range []struct{ method, path string }{
		{"POST", "/2.0/repositories/ws/git-upload-pack"},
		{"POST", "/org/repo.git/git-upload-pack"},
		{"PUT", "/x"}, {"PATCH", "/x"}, {"DELETE", "/x"},
	} {
		assert.False(t, throughSBX(false, c.method, c.path), "%s %s on an API host", c.method, c.path)
	}

	// The differences: kojo-proxy sends these without the credential or
	// refuses them, sbx lets them through with it. Each is git's own
	// request written another way, lists the refs a fetch lists, names an
	// API version no forge uses, or names no endpoint.
	for _, c := range []struct {
		gitFetch     bool
		method, path string
	}{
		{true, "GET", "/acme/api.git/info/refs"},                             // the dumb protocol (sbx matches no query)
		{true, "GET", "/acme/api.git/info/refs?service=git-receive-pack"},    // a push's discovery; the push is refused
		{true, "GET", "/acme/api.git/info/refs?service=git-upload-pack&x=1"}, //
		{true, "GET", "/acme/api.git/INFO/REFS?service=git-upload-pack"},     // sbx matches without regard to case
		{true, "GET", "/acme//api.git/info/refs?service=git-upload-pack"},    // paths sbx cleans into git's
		{true, "GET", "/acme/api.git/info/refs/?service=git-upload-pack"},    //
		{true, "GET", "/acme/api.git/info%2Frefs?service=git-upload-pack"},   // escapes sbx decodes into one
		{true, "GET", "/api/v2/x/info/refs?service=git-upload-pack"},         // an API version no forge uses
		{true, "POST", "/org/repo.git/git-upload-packs"},                     // a last segment that starts with git-u
		{true, "POST", "/org/repo/git-upload-archive"},                       //
		{true, "POST", "/org/repo.GIT/GIT-UPLOAD-PACK"},                      // sbx matches without regard to case
		{true, "POST", "/org/repo.git//git-upload-pack"},                     // paths sbx cleans into a fetch path
		{true, "POST", "/org/./repo.git/git-upload-pack"},                    //
		{true, "POST", "/org/repo.git/git-upload-pack/"},                     //
		{true, "POST", "/a/b.git%2Fgit-upload-pack"},                         // escapes sbx decodes into one
		{true, "POST", "/a/b/git-upload-p%61ck"},                             //
		{true, "POST", "/api/v2/x/git-upload-pack"},                          // an API version no forge uses
		{true, "POST", "/"},                      // no segment at all
		{true, "PROPFIND", "/acme/api.git/HEAD"}, // a method no forge serves
		{false, "GET", "/jwt/auth"},              // API hosts serve no registry
	} {
		assert.True(t, throughSBX(c.gitFetch, c.method, c.path), "%s %s gets through on sbx", c.method, c.path)
	}
}

// TestReadOnlyRulesAreCanonical holds the rules to what sbx accepts and to
// the one trap of its matching: a negated class that does not exclude "/"
// matches it.
func TestReadOnlyRulesAreCanonical(t *testing.T) {
	for _, r := range append(readOnlyRules(true), readOnlyRules(false)...) {
		require.NotEmpty(t, r.Methods)
		if r.Path == "" {
			continue
		}
		assert.True(t, strings.HasPrefix(r.Path, "/"), r.Path)
		assert.NotContains(t, r.Path, "?", r.Path)
		assert.NotContains(t, r.Path, "//", r.Path)
		assert.NotContains(t, r.Path, "/./", r.Path)
		assert.NotContains(t, r.Path, "/../", r.Path)
		assert.False(t, strings.HasSuffix(r.Path, "/"), r.Path)
		for rest := r.Path; ; {
			i := strings.Index(rest, "[")
			if i < 0 {
				break
			}
			end := strings.Index(rest[i:], "]")
			require.Positive(t, end, r.Path)
			class := rest[i+1 : i+end]
			assert.True(t, strings.HasPrefix(class, "!") && strings.Contains(class, "/"), "%s: class [%s] must exclude /", r.Path, class)
			rest = rest[i+end+1:]
		}
	}
}

func TestRulesFingerprint(t *testing.T) {
	git, api := rulesFingerprint(readOnlyRules(true)), rulesFingerprint(readOnlyRules(false))
	assert.Len(t, git, 16)
	assert.NotEqual(t, git, api)
	assert.Equal(t, git, rulesFingerprint(readOnlyRules(true)), "stable")
	changed := readOnlyRules(true)
	changed[1].Path += "x"
	assert.NotEqual(t, git, rulesFingerprint(changed))
}
