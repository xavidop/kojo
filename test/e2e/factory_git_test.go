//go:build e2e

package e2e_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// factoryYAML is where a repository keeps its merge policy.
const factoryYAML = ".factory/factory.yaml"

// fileOn reads a file of the demo repository on a branch: its text and blob
// SHA, and false when the branch has no such file.
func (s stack) fileOn(t *testing.T, branch, path string) (text, sha string, ok bool) {
	t.Helper()
	var got struct {
		Content string `json:"content"`
		SHA     string `json:"sha"`
	}
	code, raw := call(t, http.MethodGet, s.forgejoURL+"/api/v1"+s.repoPath()+"/contents/"+path+"?ref="+url.QueryEscape(branch),
		"token "+s.forgejoToken, nil, &got)
	if code == http.StatusNotFound {
		return "", "", false
	}
	require.Equal(t, http.StatusOK, code, "forgejo GET %s on %s: %s", path, branch, raw)
	b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(got.Content, "\n", ""))
	require.NoError(t, err)
	return string(b), got.SHA, true
}

// mergePR merges a pull request of the demo repository as the maintainer,
// deletes its branch, and returns the merge commit. Forgejo answers 405
// while it still checks whether the pull request can be merged, so that is
// tried again.
func (s stack) mergePR(t *testing.T, number int) string {
	t.Helper()
	path := fmt.Sprintf("%s/api/v1%s/pulls/%d/merge", s.forgejoURL, s.repoPath(), number)
	var code int
	var raw []byte
	eventually(t, 30*time.Second, fmt.Sprintf("Forgejo to merge #%d", number), func() bool {
		code, raw = call(t, http.MethodPost, path, "token "+s.forgejoToken, map[string]any{"Do": "merge", "delete_branch_after_merge": true}, nil)
		return code < 300
	}, func() string { return fmt.Sprintf("HTTP %d: %s", code, raw) })
	var pr struct {
		MergeCommitSHA string `json:"merge_commit_sha"`
	}
	s.forgejo(t, http.MethodGet, fmt.Sprintf("%s/pulls/%d", s.repoPath(), number), nil, &pr)
	require.NotEmpty(t, pr.MergeCommitSHA, "#%d has no merge commit", number)
	return pr.MergeCommitSHA
}

// removeFromMain deletes files from the demo repository's main branch the
// way people must there, since main is protected: a branch, a pull request,
// a merge.
func (s stack) removeFromMain(t *testing.T, paths ...string) {
	t.Helper()
	var files []map[string]string
	for _, p := range paths {
		if _, sha, ok := s.fileOn(t, "main", p); ok {
			files = append(files, map[string]string{"operation": "delete", "path": p, "sha": sha})
		}
	}
	if len(files) == 0 {
		return
	}
	branch := "e2e-cleanup-" + randomHex(t, 4)
	s.forgejo(t, http.MethodPost, s.repoPath()+"/contents", map[string]any{
		"branch": "main", "new_branch": branch, "message": "e2e: remove what the test added", "files": files,
	}, nil)
	var pr struct {
		Number int `json:"number"`
	}
	s.forgejo(t, http.MethodPost, s.repoPath()+"/pulls", map[string]any{"head": branch, "base": "main", "title": "e2e: remove what the test added"}, &pr)
	s.mergePR(t, pr.Number)
}

// factoryObject is what GET /config/object answers for a repository's
// merge policy.
type factoryObject struct {
	Revision struct {
		ID      string         `json:"id"`
		Author  string         `json:"author"`
		Content map[string]any `json:"content"`
	} `json:"revision"`
	GitManaged bool `json:"git_managed"`
	Pending    *struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"pending"`
}

func (s stack) factoryObject(t *testing.T, scope, object string) factoryObject {
	t.Helper()
	var out factoryObject
	s.kojo(t, http.MethodGet, objectPath(scope, object), nil, &out)
	return out
}

// proposal is the 202 answer to an edit of a setting kept in .factory/.
type proposal struct {
	Updated     bool `json:"updated"`
	PullRequest struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"pull_request"`
}

// editPolicy saves the repository's merge policy with that approval
// timeout and requires the 202 of a setting kept in git.
func (s stack) editPolicy(t *testing.T, scope, timeout string) proposal {
	t.Helper()
	var out proposal
	code, raw := call(t, http.MethodPut, s.kojoURL+"/api/v1"+objectPath(scope, "settings/merge_policy"), "Bearer "+s.kojoToken,
		map[string]any{"content": map[string]any{"mode": "draft_only", "approval_timeout": timeout}, "message": "e2e: answer in " + timeout}, &out)
	require.Equal(t, http.StatusAccepted, code, "an edit of a setting kept in .factory/ is a pull request: %s", raw)
	require.Positive(t, out.PullRequest.Number, "%s", raw)
	return out
}

// botPR reads a pull request of the demo repository and requires that the
// bot opened it from a kojo/* branch.
func (s stack) botPR(t *testing.T, number int) pullRequest {
	t.Helper()
	var pr pullRequest
	s.forgejo(t, http.MethodGet, fmt.Sprintf("%s/pulls/%d", s.repoPath(), number), nil, &pr)
	assert.Equal(t, s.bot, pr.User.Login)
	assert.True(t, strings.HasPrefix(pr.Head.Ref, "kojo/"), "kōjō only pushes to kojo/* branches, got %q", pr.Head.Ref)
	assert.Equal(t, "main", pr.Base.Ref)
	return pr
}

// TestSettingsEditedInKojoGoToTheRepository: an admin moves the demo
// repository's merge policy into .factory/factory.yaml through a pull
// request, and merges it. From then on an edit of the policy in kōjō is a
// pull request on the file, a second edit updates the same pull request,
// and the edit takes effect when a person merges it.
func TestSettingsEditedInKojoGoToTheRepository(t *testing.T) {
	s := theStack(t, false)
	s.enableRepo(t)
	scope, object := "repo:"+s.repo, "settings/merge_policy"

	// Start without the file: a run that stopped halfway may have left it.
	s.removeFromMain(t, factoryYAML)
	eventually(t, 30*time.Second, "the policy to be kept in kōjō", func() bool {
		return !s.factoryObject(t, scope, object).GitManaged
	}, func() string { return "still git_managed" })
	s.keepObject(t, scope, object, map[string]any{"inherit": true})
	t.Cleanup(func() { s.removeFromMain(t, factoryYAML) })

	// The repository's own policy, kept in kōjō for now: a revision.
	s.putObject(t, scope, object, map[string]any{"mode": "draft_only", "approval_timeout": "40m"}, "e2e: the repository's own policy")

	// Move it to the repository.
	var mv struct {
		PullRequest struct {
			Number int    `json:"number"`
			URL    string `json:"url"`
		} `json:"pull_request"`
		Created []string `json:"created"`
	}
	code, raw := call(t, http.MethodPost, s.kojoURL+"/api/v1/repos/"+s.repo+"/factory", "Bearer "+s.kojoToken, nil, &mv)
	require.Equal(t, http.StatusAccepted, code, "the move: %s", raw)
	require.Positive(t, mv.PullRequest.Number)
	assert.Contains(t, mv.Created, factoryYAML)
	moved := s.botPR(t, mv.PullRequest.Number)
	assert.True(t, strings.HasPrefix(moved.Head.Ref, "kojo/config-move-to-repository"), moved.Head.Ref)
	file, _, ok := s.fileOn(t, moved.Head.Ref, factoryYAML)
	require.True(t, ok, "the move's branch has no %s", factoryYAML)
	assert.Contains(t, file, "approval_timeout: 40m\n", "written as it was typed, not 40m0s")
	t.Logf("move: #%d, %s:\n%s", mv.PullRequest.Number, factoryYAML, file)

	// The merge's push makes the file's policy the active revision, written
	// by git at the merge commit. Wait for it, so that what follows is not
	// that revision.
	moveCommit := s.mergePR(t, mv.PullRequest.Number)
	var before factoryObject
	eventually(t, 60*time.Second, "the moved policy to come from git", func() bool {
		before = s.factoryObject(t, scope, object)
		return before.GitManaged && before.Revision.Author == "git:"+moveCommit[:12]
	}, func() string { return fmt.Sprintf("%+v", before) })
	assert.True(t, strings.HasPrefix(fmt.Sprint(before.Revision.Content["approval_timeout"]), "40m"), "%+v", before.Revision.Content)

	// An edit is a pull request now, and changes nothing live.
	first := s.editPolicy(t, scope, "45m")
	assert.False(t, first.Updated, "the first edit opens a pull request")
	pr := s.botPR(t, first.PullRequest.Number)
	file, _, ok = s.fileOn(t, pr.Head.Ref, factoryYAML)
	require.True(t, ok)
	assert.Contains(t, file, "approval_timeout: 45m")
	now := s.factoryObject(t, scope, object)
	assert.Equal(t, before.Revision.ID, now.Revision.ID, "nothing changes in kōjō before the merge")
	require.NotNil(t, now.Pending, "the object names its open pull request")
	assert.Equal(t, first.PullRequest.Number, now.Pending.Number)

	// A second edit goes into the same pull request.
	second := s.editPolicy(t, scope, "50m")
	assert.True(t, second.Updated, "the second edit updates the open pull request")
	assert.Equal(t, first.PullRequest.Number, second.PullRequest.Number)
	file, _, _ = s.fileOn(t, pr.Head.Ref, factoryYAML)
	assert.Contains(t, file, "approval_timeout: 50m")
	assert.NotContains(t, file, "45m")

	// A person merges it: the push makes it live.
	editCommit := s.mergePR(t, first.PullRequest.Number)
	var last factoryObject
	// kōjō keeps the pending pull request 60 s per replica, so the object
	// may name it for that long after the merge.
	eventually(t, 90*time.Second, "the merged policy to be live", func() bool {
		last = s.factoryObject(t, scope, object)
		return last.Revision.Author == "git:"+editCommit[:12] && last.Pending == nil
	}, func() string { return fmt.Sprintf("%+v", last) })
	assert.True(t, last.GitManaged)
	assert.True(t, strings.HasPrefix(fmt.Sprint(last.Revision.Content["approval_timeout"]), "50m"), "%+v", last.Revision.Content)
}
