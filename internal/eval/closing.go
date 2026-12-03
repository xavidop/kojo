package eval

import (
	"regexp"
	"strconv"
	"strings"
)

// IssueRef is an issue a pull request's description closes. Repo is the
// repository path the reference names (owner/name, a GitLab group path), or
// empty for the pull request's own repository.
type IssueRef struct {
	Repo   string
	Number int
}

// The forges' closing keywords. GitHub, Forgejo and Gitea close an issue
// for "close", "fix" and "resolve" in their forms (closes, fixed, ...),
// followed by one reference; GitLab also knows the -ing forms and
// "implement", and a list of references ("Closes #1, #2 and #3").
var (
	closingKeywords = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\b:?[ \t]+`)
	gitlabKeywords  = regexp.MustCompile(`(?i)\b(?:clos(?:e[sd]?|ing)|fix(?:e[sd]|ing)?|resolv(?:e[sd]?|ing)|implement(?:s|ed|ing)?)\b:?[ \t]+(?:issues?[ \t]+)?`)

	refURL   = regexp.MustCompile(`^https?://[^\s/]+/([^\s#?]+?)/(?:-/)?issues/(\d+)\b`)
	refQual  = regexp.MustCompile(`^([\w.-]+(?:/[\w.-]+)+)#(\d+)\b`)
	refLocal = regexp.MustCompile(`^#(\d+)\b`)
	refSep   = regexp.MustCompile(`^(?:[ \t]*,[ \t]*(?:and[ \t]+)?|[ \t]+and[ \t]+)`)
)

// ClosingIssues returns the distinct issues a pull request's description
// closes by the forge's closing keywords, in the order they appear. A
// reference to repo (owner/name), the pull request's own repository, has an
// empty Repo however it was written.
func ClosingIssues(forgeName, repo, body string) []IssueRef {
	keywords, lists := closingKeywords, false
	if forgeName == "gitlab" {
		keywords, lists = gitlabKeywords, true
	}
	var out []IssueRef
	seen := map[IssueRef]bool{}
	for _, loc := range keywords.FindAllStringIndex(body, -1) {
		rest := body[loc[1]:]
		for {
			ref, n := parseIssueRef(rest)
			if n == 0 {
				break
			}
			if strings.EqualFold(ref.Repo, repo) {
				ref.Repo = ""
			}
			key := IssueRef{Repo: strings.ToLower(ref.Repo), Number: ref.Number}
			if !seen[key] {
				seen[key] = true
				out = append(out, ref)
			}
			rest = rest[n:]
			if !lists {
				break
			}
			sep := refSep.FindString(rest)
			if sep == "" {
				break
			}
			rest = rest[len(sep):]
		}
	}
	return out
}

// parseIssueRef reads one issue reference at the start of s and returns it
// with its length, or a zero length.
func parseIssueRef(s string) (IssueRef, int) {
	if m := refURL.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[2])
		return IssueRef{Repo: m[1], Number: n}, len(m[0])
	}
	if m := refQual.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[2])
		return IssueRef{Repo: m[1], Number: n}, len(m[0])
	}
	if m := refLocal.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		return IssueRef{Number: n}, len(m[0])
	}
	return IssueRef{}, 0
}
