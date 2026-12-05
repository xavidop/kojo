package sbx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/sandbox"
)

// httpRule is one sandbox-scoped HTTP rule: the methods it applies to and
// the path glob it matches. An empty Path is sbx's default, "/**".
type httpRule struct {
	Methods []string
	Path    string
}

// fetchPrefix is how git's fetch is recognised: the last segment of its
// path starts with it (git-upload-pack).
const fetchPrefix = "git-u"

// refsDir and refsName are the last two segments of git's ref discovery,
// .../info/refs?service=git-upload-pack. sbx's rules match no query.
const (
	refsDir  = "info"
	refsName = "refs"
)

// anyChar is a glob class for one character of a segment. sbx's negated
// class matches "/" unless it lists it, so every class here lists it.
const anyChar = "[!/]"

// apiRoutes are the path prefixes of the forges' APIs on a host that also
// serves git: Forgejo's and Gitea's /api/v1, GitHub Enterprise Server's
// /api/v3 and /api/graphql, GitLab's /api/v4 and /api/graphql,
// bitbucket.org's /api/1.0 and /api/2.0 and its /!api alias, Forgejo's
// /api/forgejo, and Gitea's and Forgejo's /api/packages. kojo-proxy takes
// any version (v?[0-9]+(.[0-9]+)?); sbx's globs have no digit class that
// was measured, so the versions forges use are listed.
var apiRoutes = []string{"api/v1", "api/v3", "api/v4", "api/1.0", "api/2.0", "api/graphql", "api/forgejo", "api/packages", "!api"}

// readOnlyRules returns the deny rules that make a credential read-only on
// sbx, for a host that serves git (gitFetch) or only an API. sbx's own
// proxy sets the credential on every request to its host, and a deny rule
// always wins over an allow rule whatever its path, so "deny everything
// except git's fetch" cannot be written as an exception: the rules match
// everything else instead. sbx cannot send a request on without the
// credential, as kojo-proxy does, so what they match is refused outright.
//
// On an API-only host one rule refuses every POST, PUT, PATCH and DELETE.
// kojo-proxy also leaves out the reads that hand out a registry or runner
// token; an API-only host (api.github.com, api.bitbucket.org) serves none.
//
// On a git host what gets through is git's fetch: a GET whose last two
// segments are info/refs after at least one other, and a POST whose last
// segment starts with "git-u" after at least one other, both outside the
// API routes. HEAD, OPTIONS and every writing method are refused; methods
// no forge serves are not named. kojo-proxy's rule (internal/proxy
// readOnlyRequest) is the exact one. This one is wider by the query (sbx's
// rules match none, so info/refs for a push or for git's older protocol
// gets through: both list the refs a fetch lists), by paths that are git's
// own written another way (other case, a longer last segment of a POST),
// and by API versions the forges do not use; no forge has a writing
// endpoint or a secret there.
func readOnlyRules(gitFetch bool) []httpRule {
	if !gitFetch {
		return []httpRule{{Methods: []string{"POST", "PUT", "PATCH", "DELETE"}}}
	}
	get := func(path string) httpRule { return httpRule{Methods: []string{"GET"}, Path: path} }
	post := func(path string) httpRule { return httpRule{Methods: []string{"POST"}, Path: path} }
	rules := []httpRule{{Methods: []string{"HEAD", "OPTIONS", "PUT", "PATCH", "DELETE"}}}
	for _, route := range apiRoutes {
		rules = append(rules, httpRule{Methods: []string{"GET", "POST"}, Path: "/**/" + route + "/**"})
	}
	// POST: the fetch itself, .../git-upload-pack. The last segment does
	// not start with fetchPrefix, or nothing comes before it.
	rules = append(rules, post("/"+fetchPrefix+"*"))
	rules = append(rules, segmentNot(post, fetchPrefix, "", false)...)
	// GET: the ref discovery, .../info/refs. The last segment is not
	// "refs", the one before it is not "info", or nothing comes before
	// those two.
	rules = append(rules, get("/*"), get("/"+refsDir+"/"+refsName))
	rules = append(rules, segmentNot(get, refsName, "", true)...)
	rules = append(rules, segmentNot(get, refsDir, "/*", true)...)
	return rules
}

// segmentNot returns rules for a segment, followed by tail, that does not
// start with name: one of its first characters differs, or it is shorter.
// When exact, it also matches a segment longer than name, so what gets past
// them is name itself.
func segmentNot(rule func(string) httpRule, name, tail string, exact bool) []httpRule {
	var rules []httpRule
	for i := range len(name) {
		rules = append(rules, rule("/**/"+strings.Repeat(anyChar, i)+notChar(name[i])+"*"+tail))
	}
	for n := 1; n < len(name); n++ {
		rules = append(rules, rule("/**/"+strings.Repeat(anyChar, n)+tail))
	}
	if exact {
		rules = append(rules, rule("/**/"+strings.Repeat(anyChar, len(name)+1)+"*"+tail))
	}
	return rules
}

// notChar is a glob class for one character of a segment other than c.
func notChar(c byte) string { return "[!/" + string(c) + "]" }

// rulesFingerprint names a rule set, so a sandbox whose rules were made from
// another set (an earlier release, or a host that changed kind) gets the
// current ones.
func rulesFingerprint(rules []httpRule) string {
	h := sha256.New()
	for _, r := range rules {
		_, _ = fmt.Fprintf(h, "%s %s\n", strings.Join(r.Methods, ","), r.Path)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// readOnlyHost is a host a read-only credential is set on, and whether it
// serves git (sandbox.HostCredential.GitFetch).
type readOnlyHost struct {
	Host     string
	GitFetch bool
}

// readOnlyHosts returns the hosts a read-only credential is set on, sorted
// and without duplicates. The rules are per host, so a credential that may
// write on the same host as a read-only one is held to them too. A host
// serves git when any read-only credential on it says so.
func readOnlyHosts(creds []sandbox.HostCredential) []readOnlyHost {
	var out []readOnlyHost
	for _, c := range creds {
		if !c.ReadOnly {
			continue
		}
		i := slices.IndexFunc(out, func(h readOnlyHost) bool { return h.Host == c.Host })
		if i < 0 {
			out = append(out, readOnlyHost{Host: c.Host, GitFetch: c.GitFetch})
			continue
		}
		out[i].GitFetch = out[i].GitFetch || c.GitFetch
	}
	slices.SortFunc(out, func(a, b readOnlyHost) int { return strings.Compare(a.Host, b.Host) })
	return out
}

// restrictReadOnly adds the read-only rules for the credentials a new sandbox
// is created with, before their values are stored.
func (s *sbxSandbox) restrictReadOnly(ctx context.Context, creds []sandbox.HostCredential) error {
	hosts := readOnlyHosts(creds)
	if len(hosts) == 0 {
		return nil
	}
	mu := s.d.lock(s.id)
	mu.Lock()
	defer mu.Unlock()
	st, err := s.d.loadState(s.id)
	if err != nil {
		return err
	}
	return s.addReadOnlyRules(ctx, &st, hosts)
}

// addReadOnlyRules gives each of hosts the read-only rules of its kind,
// recording each rule's ID in the state as soon as sbx gives it, so an
// interrupted call leaves nothing unaccounted for and the next one carries
// on where it stopped.
//
// A host whose rules were made from another rule set gets the current set
// first, and loses the old one after, so it is never without rules while a
// credential is stored for it.
func (s *sbxSandbox) addReadOnlyRules(ctx context.Context, st *state, hosts []readOnlyHost) error {
	for _, h := range hosts {
		rules := readOnlyRules(h.GitFetch)
		fp := rulesFingerprint(rules)
		if st.ReadOnlyRules[h.Host] != fp {
			if st.ReadOnlyRules == nil {
				st.ReadOnlyRules = map[string]string{}
			}
			if ids := st.ReadOnly[h.Host]; len(ids) > 0 {
				if st.ReadOnlyRetired == nil {
					st.ReadOnlyRetired = map[string][]string{}
				}
				st.ReadOnlyRetired[h.Host] = append(st.ReadOnlyRetired[h.Host], ids...)
				delete(st.ReadOnly, h.Host)
			}
			st.ReadOnlyRules[h.Host] = fp
			if err := s.d.states.save(*st); err != nil {
				return err
			}
		}
		for _, r := range rules[min(len(st.ReadOnly[h.Host]), len(rules)):] {
			out, err := s.d.mustOutput(ctx, "add read-only rule for "+h.Host, policyDenyHTTPArgs(s.id, h.Host, r), nil)
			if err != nil {
				return err
			}
			ruleID, err := addedRuleID(out)
			if err != nil {
				return fmt.Errorf("sbx: add read-only rule for %s: %w", h.Host, err)
			}
			if st.ReadOnly == nil {
				st.ReadOnly = map[string][]string{}
			}
			st.ReadOnly[h.Host] = append(st.ReadOnly[h.Host], ruleID)
			if err := s.d.states.save(*st); err != nil {
				return err
			}
		}
		if err := s.removeRules(ctx, st, st.ReadOnlyRetired, h.Host); err != nil {
			return err
		}
	}
	return nil
}

// removeReadOnlyRules removes every recorded read-only rule of hosts by ID.
func (s *sbxSandbox) removeReadOnlyRules(ctx context.Context, st *state, hosts []string) error {
	if len(hosts) == 0 {
		return nil
	}
	for _, host := range hosts {
		if err := s.removeRules(ctx, st, st.ReadOnlyRetired, host); err != nil {
			return err
		}
		if err := s.removeRules(ctx, st, st.ReadOnly, host); err != nil {
			return err
		}
		delete(st.ReadOnlyRules, host)
	}
	return s.d.states.save(*st)
}

// removeRules removes the rules ids[host] names, the last one first, saving
// the state after each, so the state's prefix stays true if it stops
// halfway. ids is one of the state's maps.
func (s *sbxSandbox) removeRules(ctx context.Context, st *state, ids map[string][]string, host string) error {
	for list := ids[host]; len(list) > 0; list = ids[host] {
		if err := s.d.must(ctx, "remove read-only rule for "+host, policyRemoveRuleArgs(s.id, list[len(list)-1]), nil); err != nil {
			return err
		}
		ids[host] = list[:len(list)-1]
		if err := s.d.states.save(*st); err != nil {
			return err
		}
	}
	delete(ids, host)
	return nil
}

// staleReadOnly returns the hosts the state has read-only rules for that are
// not in want, sorted.
func staleReadOnly(st state, want []readOnlyHost) []string {
	var out []string
	add := func(host string) {
		if !slices.ContainsFunc(want, func(h readOnlyHost) bool { return h.Host == host }) && !slices.Contains(out, host) {
			out = append(out, host)
		}
	}
	for host := range st.ReadOnly {
		add(host)
	}
	for host := range st.ReadOnlyRetired {
		add(host)
	}
	for host := range st.ReadOnlyRules {
		add(host)
	}
	slices.Sort(out)
	return out
}
