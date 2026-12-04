package sbx

import (
	"context"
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

// readOnlyHosts returns the hosts a read-only credential is set on, sorted
// and without duplicates. The rules are per host, so a credential that may
// write on the same host as a read-only one is held to them too.
func readOnlyHosts(creds []sandbox.HostCredential) []string {
	var out []string
	for _, c := range creds {
		if c.ReadOnly && !slices.Contains(out, c.Host) {
			out = append(out, c.Host)
		}
	}
	slices.Sort(out)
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

// addReadOnlyRules adds the read-only rules each of hosts does not have yet,
// recording each rule's ID in the state as soon as sbx gives it, so an
// interrupted call leaves nothing unaccounted for and the next one carries
// on where it stopped.
func (s *sbxSandbox) addReadOnlyRules(ctx context.Context, st *state, hosts []string) error {
	rules := readOnlyRules()
	for _, host := range hosts {
		if len(st.ReadOnly[host]) > len(rules) {
			// Recorded by a release with other rules: start again.
			if err := s.removeReadOnlyRules(ctx, st, []string{host}); err != nil {
				return err
			}
		}
		for _, r := range rules[len(st.ReadOnly[host]):] {
			out, err := s.d.mustOutput(ctx, "add read-only rule for "+host, policyDenyHTTPArgs(s.id, host, r), nil)
			if err != nil {
				return err
			}
			ruleID, err := addedRuleID(out)
			if err != nil {
				return fmt.Errorf("sbx: add read-only rule for %s: %w", host, err)
			}
			if st.ReadOnly == nil {
				st.ReadOnly = map[string][]string{}
			}
			st.ReadOnly[host] = append(st.ReadOnly[host], ruleID)
			if err := s.d.states.save(*st); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeReadOnlyRules removes the recorded read-only rules of hosts by ID,
// the last one first, so the state's prefix stays true if it stops halfway.
func (s *sbxSandbox) removeReadOnlyRules(ctx context.Context, st *state, hosts []string) error {
	if len(hosts) == 0 {
		return nil
	}
	for _, host := range hosts {
		for ids := st.ReadOnly[host]; len(ids) > 0; ids = st.ReadOnly[host] {
			if err := s.d.must(ctx, "remove read-only rule for "+host, policyRemoveRuleArgs(s.id, ids[len(ids)-1]), nil); err != nil {
				return err
			}
			st.ReadOnly[host] = ids[:len(ids)-1]
			if err := s.d.states.save(*st); err != nil {
				return err
			}
		}
		delete(st.ReadOnly, host)
	}
	return s.d.states.save(*st)
}

// staleReadOnly returns the hosts the state has read-only rules for that are
// not in want, sorted.
func staleReadOnly(st state, want []string) []string {
	var out []string
	for host := range st.ReadOnly {
		if !slices.Contains(want, host) {
			out = append(out, host)
		}
	}
	slices.Sort(out)
	return out
}
