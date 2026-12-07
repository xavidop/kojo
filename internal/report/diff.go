package report

import (
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/store"
)

// maxDiff bounds the part of a session's diff a report shows.
const maxDiff = 1 << 20

// DiffFile is one file of the session's change.
type DiffFile struct {
	// Name is the path in the workspace: a linked repository's files are
	// under .kojo/linked/<name>.
	Name    string
	Status  string // new, deleted or empty
	Added   int
	Removed int
	Rows    []DiffRow
}

// DiffRow is one line of a file's diff.
type DiffRow struct {
	// Kind is hunk, add, del, ctx or meta.
	Kind string
	// A and B are the line's numbers in the old and the new version; 0
	// where it has none.
	A, B int
	Text string
	// Step is the replay number of the step that wrote the line, 0 for a
	// line no block covers; NoStep marks a changed line no tool call wrote
	// (a kit's setup, a check of the goal critic).
	Step   int
	NoStep bool
	// StepTitle says what the step was.
	StepTitle string
}

// parseDiff reads a unified diff as git writes it, at most maxDiff bytes of
// it, and gives each changed line the step that wrote it.
func parseDiff(patch string, prov *store.Provenance) (files []DiffFile, cut bool) {
	if len(patch) > maxDiff {
		patch = patch[:strings.LastIndexByte(patch[:maxDiff], '\n')+1]
		cut = true
	}
	owners := provenanceFiles(prov)
	var f *DiffFile
	var owner *store.FileProvenance
	a, b := 0, 0
	inHunk := false
	finish := func() {
		if f != nil {
			files = append(files, *f)
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			finish()
			f, inHunk = &DiffFile{Name: gitPath(line)}, false
			owner = owners[f.Name]
			continue
		case f == nil:
			continue
		case !inHunk && strings.HasPrefix(line, "new file mode"):
			f.Status = "new"
			continue
		case !inHunk && strings.HasPrefix(line, "deleted file mode"):
			f.Status = "deleted"
			continue
		case !inHunk && strings.HasPrefix(line, "--- "), !inHunk && strings.HasPrefix(line, "+++ "):
			continue
		case !inHunk && strings.HasPrefix(line, "Binary files "):
			f.Rows = append(f.Rows, DiffRow{Kind: "meta", Text: "Binary file changed"})
			continue
		case strings.HasPrefix(line, "@@"):
			a, b = hunkStart(line)
			inHunk = true
			f.Rows = append(f.Rows, DiffRow{Kind: "hunk", Text: line})
			continue
		case !inHunk:
			continue
		}
		switch {
		case strings.HasPrefix(line, "+"):
			row := DiffRow{Kind: "add", B: b, Text: line[1:]}
			annotate(&row, owner, prov, false)
			f.Rows = append(f.Rows, row)
			f.Added++
			b++
		case strings.HasPrefix(line, "-"):
			row := DiffRow{Kind: "del", A: a, Text: line[1:]}
			annotate(&row, owner, prov, true)
			f.Rows = append(f.Rows, row)
			f.Removed++
			a++
		case strings.HasPrefix(line, "\\"):
			f.Rows = append(f.Rows, DiffRow{Kind: "meta", Text: line})
		default:
			f.Rows = append(f.Rows, DiffRow{Kind: "ctx", A: a, B: b, Text: strings.TrimPrefix(line, " ")})
			a++
			b++
		}
	}
	finish()
	return files, cut
}

// gitPath is the new path a "diff --git a/x b/y" line names.
func gitPath(line string) string {
	rest := strings.TrimPrefix(line, "diff --git ")
	if i := strings.LastIndex(rest, " b/"); i >= 0 {
		return rest[i+3:]
	}
	if i := strings.LastIndex(rest, ` "b/`); i >= 0 {
		return strings.TrimSuffix(rest[i+4:], `"`)
	}
	return rest
}

// hunkStart reads the first old and new line numbers of "@@ -a,b +c,d @@".
func hunkStart(line string) (a, b int) {
	fields := strings.Fields(line)
	num := func(s string) int {
		s = strings.TrimLeft(s, "-+")
		if i := strings.IndexByte(s, ','); i >= 0 {
			s = s[:i]
		}
		n, _ := strconv.Atoi(s)
		return n
	}
	if len(fields) >= 3 {
		a, b = num(fields[1]), num(fields[2])
	}
	return a, b
}

// provenanceFiles maps each file of the provenance to its path in the
// workspace, the way the session's diff names it.
func provenanceFiles(prov *store.Provenance) map[string]*store.FileProvenance {
	out := map[string]*store.FileProvenance{}
	if prov == nil {
		return out
	}
	for i := range prov.Repos {
		rp := &prov.Repos[i]
		for j := range rp.Files {
			f := &rp.Files[j]
			path := f.Path
			if rp.Dir != "" {
				path = rp.Dir + "/" + f.Path
			}
			out[path] = f
		}
	}
	return out
}

// annotate gives a changed row the step whose block covers it.
func annotate(row *DiffRow, f *store.FileProvenance, prov *store.Provenance, removed bool) {
	if f == nil {
		return
	}
	blocks, n := f.Added, row.B
	if removed {
		blocks, n = f.Removed, row.A
	}
	for _, bl := range blocks {
		if n < bl.Start || n > bl.End {
			continue
		}
		if bl.Step == "" {
			row.NoStep = true
			return
		}
		// A call of an MCP server's tool is not on the page (mcpTool):
		// a line it wrote links to no step and names no tool.
		if s, ok := prov.Steps[bl.Step]; ok && !strings.Contains(s.Tool, "__") {
			row.Step, row.StepTitle = s.Seq, scrub(stepTitle(s))
		}
		return
	}
}

// stepTitle names a provenance step: its number, tool, skill and intent.
func stepTitle(s store.ProvenanceStep) string {
	t := "Step " + strconv.Itoa(s.Seq) + ": " + s.Tool
	if s.Skill != "" {
		t += " in " + s.Skill
	}
	if s.Intent != "" {
		t += " — " + s.Intent
	}
	return t
}
