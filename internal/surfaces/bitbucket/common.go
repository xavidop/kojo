package bitbucket

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// branchPrefix is the only namespace the core may push to.
const branchPrefix = "kojo/"

// fullSHA matches a full SHA-1 commit hash.
var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// shortSHA matches an abbreviated or full commit hash.
var shortSHA = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// checkBranch refuses every branch outside kojo/*: what CreateBranch
// writes, and what CommitFiles writes unless writableBranch allows a
// person's pull request branch.
func checkBranch(name string) error {
	rest, ok := strings.CutPrefix(name, branchPrefix)
	if !ok || rest == "" {
		return fmt.Errorf("bitbucket: refusing to write to branch %q: kōjō only pushes to kojo/* branches", name)
	}
	if !validRefName(name) {
		return fmt.Errorf("bitbucket: %q is not a valid branch name", name)
	}
	return nil
}

// validRefName applies the rules of git-check-ref-format that matter for a
// branch name sent in a URL or a form field.
func validRefName(name string) bool {
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return false
	}
	for seg := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "-") || strings.HasSuffix(seg, ".lock") {
			return false
		}
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\\"", r) {
			return false
		}
	}
	return true
}

// checkChanges validates the files of one commit: clean relative paths,
// nothing inside .git, regular file modes only, no path twice. A path may
// not hold a double quote or a backslash, which a multipart field name
// would have to escape.
func checkChanges(changes []forge.FileChange) error {
	if len(changes) == 0 {
		return fmt.Errorf("bitbucket: a commit needs at least one file change")
	}
	seen := make(map[string]bool, len(changes))
	for _, c := range changes {
		p := c.Path
		if p == "" || p == "." || strings.HasPrefix(p, "/") || path.Clean(p) != p ||
			p == ".." || strings.HasPrefix(p, "../") || strings.ContainsFunc(p, unicode.IsControl) {
			return fmt.Errorf("bitbucket: %q is not a clean path relative to the repository root", p)
		}
		if strings.ContainsAny(p, `"\`) {
			return fmt.Errorf("bitbucket: %q has a double quote or a backslash, which the commit API cannot take", p)
		}
		for seg := range strings.SplitSeq(p, "/") {
			if strings.EqualFold(seg, ".git") {
				return fmt.Errorf("bitbucket: refusing to write inside .git: %q", p)
			}
		}
		if seen[p] {
			return fmt.Errorf("bitbucket: %q is changed twice in one commit", p)
		}
		seen[p] = true
		if !c.Delete && c.Mode != "" && c.Mode != "100644" && c.Mode != "100755" {
			return fmt.Errorf("bitbucket: %q has file mode %q: only 100644 and 100755 are allowed", p, c.Mode)
		}
	}
	return nil
}

// mentions reports whether text mentions the account. Bitbucket writes a
// mention into the raw text as @{account_id}, the Atlassian account ID in
// braces. A bare @name is not a mention: names are not unique on
// Bitbucket, so it names nobody in particular.
func mentions(text string, a apiAccount) bool {
	return a.AccountID != "" && strings.Contains(strings.ToLower(text), "@{"+strings.ToLower(a.AccountID)+"}")
}

// globMatch reports whether a branch restriction's pattern matches name.
// Bitbucket's patterns know one wildcard, *, which matches any run of
// characters, slashes included ("PROJECT-*" matches a branch of that name
// "even in a name space").
func globMatch(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	rest, ok := strings.CutPrefix(name, parts[0])
	if !ok {
		return false
	}
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(rest, mid)
		if i < 0 {
			return false
		}
		rest = rest[i+len(mid):]
	}
	return len(rest) >= len(last) && strings.HasSuffix(rest, last)
}

// escapePath escapes every segment of a slash-separated path and keeps the
// slashes.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// present reports whether a JSON field was there and not null.
func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// basicAuth is the credentials part of a Basic Authorization header.
func basicAuth(user, password string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
}

// bbqlString quotes s as a string of Bitbucket's query language.
func bbqlString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
