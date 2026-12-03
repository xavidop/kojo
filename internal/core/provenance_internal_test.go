package core

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/store"
)

// provenanceRun is a finished session whose change spans files files of
// the session's own repository, each written by one of two steps.
func provenanceRun(files int, summary string) *run {
	p := &store.Provenance{Steps: map[string]store.ProvenanceStep{
		"stp_a": {Seq: 7, Tool: "edit_file", Skill: "fix-bug", Intent: "count with the same filter"},
		"stp_b": {Seq: 9, Tool: "exec", Skill: "fix-bug", Intent: "ran gofmt -w @team *now*"},
	}}
	rp := store.RepoProvenance{Repo: "github/acme/api"}
	for i := 0; i < files; i++ {
		rp.Files = append(rp.Files, store.FileProvenance{Path: fmt.Sprintf("internal/users/file%03d.go", i), Status: "M",
			Added:   []store.LineBlock{{Start: 3, End: 5, Step: "stp_a"}, {Start: 6, End: 6, Step: "stp_b"}, {Start: 9, End: 9, Step: "stp_a"}},
			Removed: []store.LineBlock{{Start: 3, End: 4, Step: "stp_a"}}})
	}
	p.Repos = []store.RepoProvenance{rp}
	return &run{
		e: &Engine{PublicURL: "https://kojo.example/"},
		ses: &store.Session{ID: "ses_1", Repo: "github/acme/api", Request: store.Request{Surface: "github", Number: 412,
			Actor: store.Actor{ID: "ana", Trusted: true}}, Result: &store.SessionResult{Provenance: p}},
		st: &state{Summary: summary},
	}
}

func TestProvenanceSection(t *testing.T) {
	t.Parallel()
	r := provenanceRun(2, "")
	c := &repoChange{diff: &diffInfo{}}

	got := r.provenanceSection(c, maxPRBody)
	want := provenanceTitle +
		"Each block of changed lines, by the step of [the session's replay](https://kojo.example/sessions/ses_1) that last wrote it: `+` are lines of the new version, `−` lines of the old version that were removed.\n\n" +
		"- `internal/users/file000.go`\n" +
		"  - +3–5, +9, −3–4: [step 7](https://kojo.example/sessions/ses_1?step=stp_a) · edit\\_file in fix\\-bug · count with the same filter\n" +
		"  - +6: [step 9](https://kojo.example/sessions/ses_1?step=stp_b) · exec in fix\\-bug · ran gofmt \\-w @\u200bteam \\*now\\*\n"
	assert.True(t, strings.HasPrefix(got, want), got)
	assert.Equal(t, 2, strings.Count(got, "\n- `internal/users/"))

	t.Run("without a public URL the steps are named, not linked", func(t *testing.T) {
		t.Parallel()
		r := provenanceRun(1, "")
		r.e.PublicURL = ""
		got := r.provenanceSection(c, maxPRBody)
		assert.Contains(t, got, "by the step of the session's replay that last wrote it")
		assert.Contains(t, got, "  - +6: step 9 · exec")
		assert.NotContains(t, got, "](")
	})

	t.Run("files past the room are counted, not listed", func(t *testing.T) {
		t.Parallel()
		r := provenanceRun(40, "")
		full := r.provenanceSection(c, maxPRBody)
		got := r.provenanceSection(c, len(full)/2)
		assert.LessOrEqual(t, len(got), len(full)/2)
		listed := strings.Count(got, "\n- `internal/users/")
		assert.Greater(t, listed, 5)
		assert.Contains(t, got, fmt.Sprintf("- %d more file(s): the session's page lists them all.\n", 40-listed))
		assert.Empty(t, r.provenanceSection(c, 200), "not even one file fits")
	})

	t.Run("a linked repository gets its own files", func(t *testing.T) {
		t.Parallel()
		r := provenanceRun(1, "")
		web := store.RepoProvenance{Repo: "github/acme/web", Dir: ".kojo/linked/web",
			Files: []store.FileProvenance{{Path: "page.ts", Status: "A", Added: []store.LineBlock{{Start: 1, End: 30, Step: "stp_b"}}}}}
		r.ses.Result.Provenance.Repos = append(r.ses.Result.Provenance.Repos, web)
		got := r.provenanceSection(&repoChange{linked: &linkedRepo{Name: "web"}, diff: &diffInfo{}}, maxPRBody)
		assert.Contains(t, got, "- `page.ts` (new)\n  - +1–30: [step 9]")
		assert.NotContains(t, got, "internal/users")
	})

	t.Run("missing provenance is said", func(t *testing.T) {
		t.Parallel()
		r := provenanceRun(1, "")
		r.ses.Result.Provenance = &store.Provenance{Missing: "a snapshot of the workspace took longer than 1m0s"}
		assert.Equal(t, provenanceTitle+"Not available for this change: a snapshot of the workspace took longer than 1m0s.\n\n",
			r.provenanceSection(c, maxPRBody))
		r.ses.Result.Provenance = nil
		assert.Empty(t, r.provenanceSection(c, maxPRBody))
	})

	t.Run("lines no tool call wrote, and files without line blocks", func(t *testing.T) {
		t.Parallel()
		r := provenanceRun(0, "")
		r.ses.Result.Provenance.Repos[0].Files = []store.FileProvenance{
			{Path: "setup.lock", Status: "A", Added: []store.LineBlock{{Start: 1, End: 4}}},
			{Path: "logo.png", Status: "M", Last: "stp_b"},
			{Path: "weird `name`.txt", Status: "D", Removed: []store.LineBlock{{Start: 1, End: 1, Step: "stp_a"}}},
		}
		got := r.provenanceSection(c, maxPRBody)
		assert.Contains(t, got, "- `setup.lock` (new)\n  - +1–4: not written by a tool call (a kit's setup or a check of the goal critic)\n")
		assert.Contains(t, got, "- `logo.png`\n  - changed by [step 9]")
		assert.Contains(t, got, "- ``weird `name`.txt`` (deleted)\n  - −1: [step 7]")
	})
}

// The section is in the part of a description that is cut: a summary too
// long for the forge pushes it out before anything of the tail goes.
func TestProvenanceSectionIsCutFirst(t *testing.T) {
	t.Parallel()
	parts := []repoChange{{diff: &diffInfo{}}}
	dec := decision{actDraftPR, "draft pull requests only"}

	short := provenanceRun(3, "Counted with the filter.")
	body := short.prBody(dec, parts, 0)
	assert.Contains(t, body, "## Where the changes came from")
	assert.Less(t, strings.Index(body, "## Where the changes came from"), strings.Index(body, "Fixes #412"))
	assert.True(t, strings.HasSuffix(body, footer("ses_1")))

	// The summary leaves room for part of the section: some files are
	// listed, the rest counted, and nothing is shortened.
	room := short.provenanceSection(&parts[0], maxPRBody)
	tail := len(body) - strings.Index(body, "Fixes #412")
	long := provenanceRun(300, strings.Repeat("s", maxPRBody-tail-len(room)-200))
	body = long.prBody(dec, parts, 0)
	assert.LessOrEqual(t, len(body), maxPRBody)
	assert.Contains(t, body, "more file(s): the session's page lists them all.")
	assert.NotContains(t, body, shortened)

	// A summary that fills the description leaves no room: the section is
	// gone, the summary is cut, the tail is whole.
	full := provenanceRun(3, strings.Repeat("ü", maxPRBody))
	body = full.prBody(dec, parts, 0)
	assert.LessOrEqual(t, len(body), maxPRBody)
	assert.True(t, utf8.ValidString(body))
	assert.NotContains(t, body, "## Where the changes came from")
	assert.Contains(t, body, shortened+"Fixes #412")
	assert.True(t, strings.HasSuffix(body, footer("ses_1")))
}

func TestParseAnalysis(t *testing.T) {
	t.Parallel()
	a, b, base := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("0", 40)
	out := "\x01F\n@@ -2,3 +2,3 @@ ctx\n@@ -5,0 +6 @@ e\n\x01B\n" + b + " 4 3 2\n" + a + " 2 2 1\n" + base + " 1 1 1\n\x01R\n" +
		a + " 2 2 1\n\x01W\n" + b + "\n\x01L\n" + b + " " + a + " kojo-step stp_b\n" + a + " " + base + " kojo-step -\n\x01E\n"
	traces, chain, err := parseAnalysis(out, 1)
	require.NoError(t, err)
	require.Len(t, traces, 1)
	assert.Equal(t, []hunk{{2, 3, 2, 3}, {5, 0, 6, 1}}, traces[0].hunks)
	assert.Equal(t, []blameGroup{{b, 3, 2}, {a, 2, 1}, {base, 1, 1}}, traces[0].fwd)
	assert.Equal(t, []blameGroup{{a, 2, 1}}, traces[0].rev)
	assert.Equal(t, b, traces[0].last)
	assert.Equal(t, []chainLink{{b, a, "stp_b"}, {a, base, "-"}}, chain)
	assert.Equal(t, []int{2, 3, 4, 6}, addedLines(traces[0].hunks))
	assert.Equal(t, []int{2, 3, 4}, removedLines(traces[0].hunks))

	owner := map[string]string{a: "stp_a", b: "stp_b"}
	assert.Equal(t, []store.LineBlock{{Start: 2, End: 2, Step: "stp_a"}, {Start: 3, End: 4, Step: "stp_b"}, {Start: 6, End: 6}},
		blocks(addedLines(traces[0].hunks), traces[0].fwd, func(sha string) string { return owner[sha] }),
		"a line no snapshot wrote has no step")

	_, _, err = parseAnalysis(strings.TrimSuffix(out, "\x01E\n"), 1)
	require.Error(t, err, "output that stops early is not trusted")
	_, _, err = parseAnalysis(out, 2)
	require.Error(t, err)
}

func TestPlainLineAndMarkdown(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "fix the count", plainLine("  fix\tthe\n\ncount\x00 ", 120))
	assert.Equal(t, "abcd…", plainLine("abcdefgh", 5))
	assert.Equal(t, `\[x\]\(javascript:\) @`+"\u200b"+`ana \#12 \<b\>`, strings.ReplaceAll(mdText("[x](javascript:) @ana #12 <b>"), `\:`, ":"))
	assert.Equal(t, "`a`", codeSpan("a"))
	assert.Equal(t, "``a`b``", codeSpan("a`b"))
	assert.Equal(t, "`` `a ``", codeSpan("`a"))
}

// BenchmarkProvenanceSnapshot measures one snapshot on a repository of
// 2,000 files through the local fake driver (real git on the host): after
// a step that changed one file, and after one that changed nothing.
func BenchmarkProvenanceSnapshot(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git is not installed")
	}
	ctx := context.Background()
	drv := fake.NewLocal(b.TempDir())
	sb, err := drv.Create(ctx, sandbox.SandboxSpec{Image: "bench"})
	require.NoError(b, err)
	files := map[string]string{}
	for i := 0; i < 2000; i++ {
		files[fmt.Sprintf("pkg%02d/file%04d.go", i%40, i)] = strings.Repeat(fmt.Sprintf("line %d of a file\n", i), 200)
	}
	fsys := fstest.MapFS{}
	for name, content := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(content)}
	}
	buf, err := tarFS(fsys)
	require.NoError(b, err)
	require.NoError(b, sb.CopyIn(ctx, sandbox.WorkspacePath, buf))
	out, err := sh(ctx, sb, "git init -q . && "+identity+" && git add -A . && git commit -q -m base && git rev-parse HEAD", nil, 0)
	require.NoError(b, err)
	r := &run{e: &Engine{}, ses: &store.Session{ID: "ses_bench"}, st: &state{BaseSHA: lastLine(out)},
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r.recordProvenance(ctx, sb, "")
	require.Empty(b, r.st.Provenance.Failed)

	b.Run("changed", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			require.NoError(b, sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile("pkg00/file0000.go", []byte(fmt.Sprintf("v%d\n", i)), 0o644)))
			r.recordProvenance(ctx, sb, "stp_x")
		}
		require.Empty(b, r.st.Provenance.Failed)
	})
	b.Run("noop exec", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = sb.Exec(ctx, sandbox.ExecRequest{Script: "true", Dir: sandbox.WorkspacePath})
		}
	})
	b.Run("unchanged", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			r.recordProvenance(ctx, sb, "stp_x")
		}
		require.Empty(b, r.st.Provenance.Failed)
	})
}
