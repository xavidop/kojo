package sbx

import "strings"

// httpRule is one sandbox-scoped HTTP rule: the methods it applies to and
// the path glob it matches. An empty Path is sbx's default, "/**".
type httpRule struct {
	Methods []string
	Path    string
}

// The two names git's fetch is recognised by: the last segment of its path
// starts with fetchPrefix (git-upload-pack) and the segment before ends in
// repoSuffix (every forge's clone URL ends in ".git").
const (
	fetchPrefix = "git-u"
	repoSuffix  = ".git"
)

// anyChar is a glob class for one character of a segment. sbx's negated
// class matches "/" unless it lists it, so every class here lists it.
const anyChar = "[!/]"

// readOnlyRules returns the deny rules that make a credential read-only on
// sbx, for the host the credential is set on. sbx's own proxy sets the
// credential on every request to its host, and a deny rule always wins over
// an allow rule whatever its path, so "deny POST except git's fetch" cannot
// be written as an exception: the rules match every other write instead.
//
// What gets through is GET, HEAD and OPTIONS (and methods no forge writes
// with), and a POST whose last segment starts with "git-u" right after a
// segment that ends in ".git", with no segment named "api". kojo-proxy's
// rule (internal/proxy readOnlyRequest) is the exact one; this one is wider
// only by paths that are git's fetch written another way (other case, a
// longer last segment, a path that is not clean), and no forge has a writing
// endpoint there.
func readOnlyRules() []httpRule {
	post := func(path string) httpRule { return httpRule{Methods: []string{"POST"}, Path: path} }
	rules := []httpRule{
		{Methods: []string{"PUT", "PATCH", "DELETE"}},
		post("/**/api/**"),
		post("/" + fetchPrefix + "*"),
	}
	// The last segment does not start with fetchPrefix: one of its first
	// characters differs, or it is shorter.
	for i := range len(fetchPrefix) {
		rules = append(rules, post("/**/"+strings.Repeat(anyChar, i)+notChar(fetchPrefix[i])+"*"))
	}
	for n := 1; n < len(fetchPrefix); n++ {
		rules = append(rules, post("/**/"+strings.Repeat(anyChar, n)))
	}
	// The segment before a fetchPrefix one does not end in repoSuffix: one
	// of its last characters differs, or it is shorter.
	for i := len(repoSuffix) - 1; i >= 0; i-- {
		rules = append(rules, post("/**/*"+notChar(repoSuffix[i])+repoSuffix[i+1:]+"/"+fetchPrefix+"*"))
	}
	for n := 1; n < len(repoSuffix); n++ {
		rules = append(rules, post("/**/"+strings.Repeat(anyChar, n)+"/"+fetchPrefix+"*"))
	}
	return rules
}

// notChar is a glob class for one character of a segment other than c.
func notChar(c byte) string { return "[!/" + string(c) + "]" }
