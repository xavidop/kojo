package sbx

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

// blockedOnSBX reports whether a request would meet one of the read-only
// rules on sbx, and which ones.
func blockedOnSBX(method, path string) []int {
	var hit []int
	for i, r := range readOnlyRules() {
		pattern := r.Path
		if pattern == "" {
			pattern = "/**"
		}
		if slices.Contains(r.Methods, method) && sbxGlob(pattern, path) {
			hit = append(hit, i)
		}
	}
	return hit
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
		{"/a/*", "/a/b", true},
		{"/a/*", "/a/b/c", false},
		{"/[!a]", "/b", true},
		{"/[!a]", "/a", false},
		{"/x[!a]y", "/x/y", true}, // a class without "/" crosses segments
		{"/x[!/a]y", "/x/y", false},
		{"/**/b", "/b", true},
		{"/**/b", "/a/c/b", true},
		{"/**/b", "/a/cb", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, sbxGlob(c.pattern, c.path), "%s ~ %s", c.pattern, c.path)
	}
}

// readOnlySamples holds, for each rule of readOnlyRules in order, a request
// that only that rule blocks. The live test sends each of them through a real
// sbx, so every rule is checked against sbx's own matching.
var readOnlySamples = []struct{ method, path string }{
	{"PUT", "/put"},                        // writing methods
	{"POST", "/api/x.git/git-upload-pack"}, // an api segment
	{"POST", "/git-upload-pack"},           // fetch with nothing before it
	{"POST", "/x.git/xit-upload-pack"},     // last segment: 1st character
	{"POST", "/x.git/gxt-upload-pack"},     // 2nd
	{"POST", "/x.git/gix-upload-pack"},     // 3rd
	{"POST", "/x.git/gitxupload-pack"},     // 4th
	{"POST", "/x.git/git-receive-pack"},    // 5th
	{"POST", "/x.git/g"},                   // short last segments
	{"POST", "/x.git/gi"},
	{"POST", "/x.git/git"},
	{"POST", "/x.git/git-"},
	{"POST", "/x.gix/git-upload-pack"}, // segment before: last character
	{"POST", "/x.gxt/git-upload-pack"}, // 2nd to last
	{"POST", "/x.xit/git-upload-pack"}, // 3rd to last
	{"POST", "/xxgit/git-upload-pack"}, // 4th to last
	{"POST", "/t/git-upload-pack"},     // short segments before
	{"POST", "/it/git-upload-pack"},
	{"POST", "/git/git-upload-pack"},
}

func TestReadOnlyRulesEachBlockTheirSample(t *testing.T) {
	rules := readOnlyRules()
	require.Len(t, readOnlySamples, len(rules))
	for i, s := range readOnlySamples {
		assert.Equal(t, []int{i}, blockedOnSBX(s.method, s.path), "%s %s should meet rule %d (%v) and no other", s.method, s.path, i, rules[i])
	}
}

// TestReadOnlyRulesMatchTheProxyRule holds sbx's rules to kojo-proxy's
// (internal/proxy readOnlyRequest): what kojo-proxy gives the credential to
// gets through, what it refuses is blocked, except the listed differences,
// none of which is a writing endpoint of any forge.
func TestReadOnlyRulesMatchTheProxyRule(t *testing.T) {
	// kojo-proxy gives these the credential.
	for _, c := range []struct{ method, path string }{
		{"GET", "/acme/api.git/info/refs"},
		{"GET", "/api/v4/projects/1/repository/files/x"},
		{"HEAD", "/api/v4/projects/1"},
		{"OPTIONS", "/"},
		{"POST", "/acme/api.git/git-upload-pack"},       // GitHub, Forgejo
		{"POST", "/acme/adder.git/git-upload-pack"},     // GitHub, Forgejo
		{"POST", "/group/sub/p.git/git-upload-pack"},    // GitLab subgroup
		{"POST", "/scm/proj/repo.git/git-upload-pack"},  // a forge under a subpath
		{"POST", "/workspace/repo.git/git-upload-pack"}, // Bitbucket
	} {
		assert.Empty(t, blockedOnSBX(c.method, c.path), "%s %s gets through", c.method, c.path)
	}

	// kojo-proxy refuses these, and sbx blocks them.
	for _, c := range []struct{ method, path string }{
		{"POST", "/acme/api.git/git-receive-pack"},
		{"POST", "/org/repo.git/git-receive-pack"},
		{"POST", "/api/v4/projects/1/repository/commits"},
		{"POST", "/api/graphql"},
		{"POST", "/graphql"},
		{"POST", "/post"},
		{"PUT", "/api/v1/repos/acme/api/contents/x"},
		{"PATCH", "/repos/acme/api/pulls/1"},
		{"DELETE", "/repos/acme/api/git/refs/heads/main"},
		{"PUT", "/acme/api.git/git-upload-pack"},
		{"PATCH", "/acme/api.git/git-upload-pack"},
		{"DELETE", "/acme/api.git/git-upload-pack"},
		{"POST", "/api/v4/projects/1/repository/files/git-upload-pack"},
		{"POST", "/api/v4/projects/1/repository/files/x.git/git-upload-pack"},
		{"POST", "/api/v1/repos/o/r/contents/x.git/git-upload-pack"},
		{"POST", "/gitlab/api/v4/x.git/git-upload-pack"},
		{"POST", "/org/API/x.git/git-upload-pack"},
		{"POST", "/api/x.git/git-upload-pack"},
		{"POST", "/git-upload-pack/../git-receive-pack"},
		{"POST", "/org/repo/git-upload-pack"},
		{"POST", "/git-upload-pack"},
		{"POST", "/org/repo.git/info/lfs/objects/batch"},
		{"POST", "/2.0/repositories/ws/repo/src"},
	} {
		assert.NotEmpty(t, blockedOnSBX(c.method, c.path), "%s %s is blocked", c.method, c.path)
	}

	// Escaped paths: whether sbx matches the path as sent or decoded, one
	// under an api segment is blocked either way.
	for _, raw := range []string{
		"/api/v4/projects/1/repository/files/x.git%2Fgit-upload-pack",
		"/api/v4/projects/1/repository/files/x.git%2fgit-upload-pack",
		"/api/v1/repos/o/r/contents/x%2egit/git-upload-pack",
	} {
		decoded := strings.NewReplacer("%2F", "/", "%2f", "/", "%2e", ".").Replace(raw)
		assert.NotEmpty(t, blockedOnSBX("POST", raw), "POST %s is blocked", raw)
		assert.NotEmpty(t, blockedOnSBX("POST", decoded), "POST %s is blocked", decoded)
	}

	// An escape outside an api segment: sbx blocks the path as sent, and
	// lets the decoded one through, as it would git's own fetch.
	assert.NotEmpty(t, blockedOnSBX("POST", "/a/b.git%2Fgit-upload-pack"))
	assert.Empty(t, blockedOnSBX("POST", "/a/b.git/git-upload-pack"))

	// The differences: kojo-proxy refuses these, sbx lets them through with
	// the credential. Each is a fetch path written another way, or names no
	// endpoint: no forge serves a write there.
	for _, path := range []string{
		"/org/repo.git/git-upload-packs",     // a last segment that starts with git-u
		"/org/repo.GIT/GIT-UPLOAD-PACK",      // sbx matches without regard to case
		"/org/repo.git//git-upload-pack",     // paths that are not clean
		"/org/./repo.git/git-upload-pack",    //
		"/org/x/../repo.git/git-upload-pack", //
		"/org/repo.git/git-upload-pack/",     // trailing slash
		"/",                                  // no segment at all
	} {
		assert.Empty(t, blockedOnSBX("POST", path), "POST %s gets through on sbx", path)
	}
}

// TestReadOnlyRulesAreCanonical holds the rules to what sbx accepts and to
// the one trap of its matching: a negated class that does not exclude "/"
// matches it.
func TestReadOnlyRulesAreCanonical(t *testing.T) {
	for _, r := range readOnlyRules() {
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
