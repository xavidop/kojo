package eval

import (
	"strconv"
	"strings"
)

// fileDiff is the part of a unified diff about one file.
type fileDiff struct {
	// Paths are the paths the part changes: one, or the old and the new
	// path of a rename or copy.
	Paths []string
	Text  string
}

// splitDiff splits a git-style unified diff (sections that start with
// "diff --git") into its files. A diff without such headers is one part per
// "--- "/"+++ " pair.
func splitDiff(diff string) []fileDiff {
	lines := strings.SplitAfter(diff, "\n")
	git := strings.HasPrefix(diff, "diff --git ") || strings.Contains(diff, "\ndiff --git ")
	var out []fileDiff
	var cur *fileDiff
	var body strings.Builder
	flush := func() {
		if cur != nil {
			cur.Text = body.String()
			out = append(out, *cur)
		}
		cur = nil
		body.Reset()
	}
	addPath := func(p string) {
		if p != "" && cur != nil && !contains(cur.Paths, p) {
			cur.Paths = append(cur.Paths, p)
		}
	}
	inHunk := false
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r\n")
		starts := false
		switch {
		case git:
			starts = strings.HasPrefix(line, "diff --git ")
		default:
			starts = strings.HasPrefix(line, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ")
		}
		if starts {
			flush()
			cur = &fileDiff{}
			inHunk = false
			if git {
				addPath(headerPath(strings.TrimPrefix(line, "diff --git ")))
			}
		}
		if cur == nil {
			continue
		}
		body.WriteString(raw)
		switch {
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case inHunk:
		case strings.HasPrefix(line, "--- "):
			addPath(sidePath(strings.TrimPrefix(line, "--- "), "a/"))
		case strings.HasPrefix(line, "+++ "):
			addPath(sidePath(strings.TrimPrefix(line, "+++ "), "b/"))
		case strings.HasPrefix(line, "rename from "), strings.HasPrefix(line, "copy from "):
			addPath(unquotePath(line[strings.Index(line, "from ")+5:]))
		case strings.HasPrefix(line, "rename to "), strings.HasPrefix(line, "copy to "):
			addPath(unquotePath(line[strings.Index(line, "to ")+3:]))
		}
	}
	flush()
	// The "diff --git" header names a path that the ---/+++ lines name
	// again; a header that could not be split leaves an empty first path.
	for i := range out {
		var ps []string
		for _, p := range out[i].Paths {
			if p != "" && !contains(ps, p) {
				ps = append(ps, p)
			}
		}
		out[i].Paths = ps
	}
	return out
}

// headerPath reads the path of a "diff --git a/P b/P" header when both
// sides are the same path (no rename), which is the only case where the
// split is not ambiguous. Otherwise it returns "" and the ---/+++ or
// rename lines name the paths.
func headerPath(rest string) string {
	if strings.HasPrefix(rest, "\"") {
		return ""
	}
	if len(rest) < 5 || (len(rest)-5)%2 != 0 {
		return ""
	}
	n := (len(rest) - 5) / 2
	if rest[:2] != "a/" || rest[2+n:2+n+3] != " b/" || rest[2:2+n] != rest[2+n+3:] {
		return ""
	}
	return rest[2 : 2+n]
}

// sidePath reads the path of a "--- a/P" or "+++ b/P" line: "" for
// /dev/null.
func sidePath(s, prefix string) string {
	if i := strings.IndexByte(s, '\t'); i >= 0 && !strings.HasPrefix(s, "\"") {
		s = s[:i] // a timestamp after the name
	}
	s = unquotePath(strings.TrimSpace(s))
	if s == "/dev/null" {
		return ""
	}
	return strings.TrimPrefix(s, prefix)
}

// unquotePath undoes git's quoting of a path with unusual characters
// ("a/caf\303\251.txt"). Go's unquoting reads the same escapes.
func unquotePath(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
	}
	return s
}

// diffPaths lists every path a diff changes, in order.
func diffPaths(diff string) []string {
	var out []string
	for _, f := range splitDiff(diff) {
		for _, p := range f.Paths {
			if !contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// filterDiff keeps the parts of a diff about files keep accepts (any of
// their paths).
func filterDiff(diff string, keep func(path string) bool) string {
	var b strings.Builder
	for _, f := range splitDiff(diff) {
		for _, p := range f.Paths {
			if keep(p) {
				b.WriteString(f.Text)
				break
			}
		}
	}
	return b.String()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
