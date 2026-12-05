package forgejo

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// branchPrefix is the only namespace the core may push to.
const branchPrefix = "kojo/"

// checkBranch refuses every branch outside kojo/*: what CreateBranch
// writes, and what CommitFiles writes unless writableBranch allows a
// person's pull request branch.
func checkBranch(name string) error {
	rest, ok := strings.CutPrefix(name, branchPrefix)
	if !ok || rest == "" {
		return fmt.Errorf("forgejo: refusing to write to branch %q: kōjō only pushes to kojo/* branches", name)
	}
	if !validRefName(name) {
		return fmt.Errorf("forgejo: %q is not a valid branch name", name)
	}
	return nil
}

// validRefName applies the rules of git-check-ref-format that matter for a
// branch name sent in a URL or a JSON body.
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
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	return true
}

// checkChanges validates the files of one commit: clean relative paths,
// nothing inside .git, regular file modes only, no path twice.
func checkChanges(changes []forge.FileChange) error {
	if len(changes) == 0 {
		return fmt.Errorf("forgejo: a commit needs at least one file change")
	}
	seen := make(map[string]bool, len(changes))
	for _, c := range changes {
		p := c.Path
		if p == "" || p == "." || strings.HasPrefix(p, "/") || path.Clean(p) != p ||
			p == ".." || strings.HasPrefix(p, "../") || strings.ContainsFunc(p, unicode.IsControl) {
			return fmt.Errorf("forgejo: %q is not a clean path relative to the repository root", p)
		}
		for seg := range strings.SplitSeq(p, "/") {
			if strings.EqualFold(seg, ".git") {
				return fmt.Errorf("forgejo: refusing to write inside .git: %q", p)
			}
		}
		if seen[p] {
			return fmt.Errorf("forgejo: %q is changed twice in one commit", p)
		}
		seen[p] = true
		if !c.Delete && c.Mode != "" && c.Mode != "100644" && c.Mode != "100755" {
			return fmt.Errorf("forgejo: %q has file mode %q: only 100644 and 100755 are allowed", p, c.Mode)
		}
	}
	return nil
}

// fileMode is the git mode of a change, 100644 unless it says 100755.
func fileMode(c forge.FileChange) string {
	if c.Mode == "100755" {
		return "100755"
	}
	return "100644"
}

// mentions reports whether text mentions login: "@login" (in any case) that
// neither follows a word character, as in an email address, nor runs on into
// a longer login.
func mentions(text, login string) bool {
	if login == "" {
		return false
	}
	lower := strings.ToLower(text)
	needle := "@" + strings.ToLower(login)
	for from := 0; ; {
		i := strings.Index(lower[from:], needle)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(needle)
		before, _ := utf8.DecodeLastRuneInString(lower[:start])
		if (start == 0 || !wordRune(before)) && endsLogin(lower[end:]) {
			return true
		}
		from = start + 1
	}
}

// endsLogin reports whether a login ends where rest begins. Logins on this
// forge may contain '-', '_' and '.', so "@kojo-dev" and "@kojo.dev" name
// someone else, while "@kojo." ends a sentence.
func endsLogin(rest string) bool {
	r, size := utf8.DecodeRuneInString(rest)
	switch {
	case rest == "":
		return true
	case wordRune(r) || r == '-':
		return false
	case r == '.':
		next, _ := utf8.DecodeRuneInString(rest[size:])
		return rest[size:] == "" || !wordRune(next)
	}
	return true
}

func wordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// branchOfRef turns refs/heads/x into x. ok is false for any other ref.
func branchOfRef(ref string) (string, bool) {
	return strings.CutPrefix(ref, "refs/heads/")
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
