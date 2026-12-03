// Package gitlab is the forge adapter for GitLab: gitlab.com or a
// self-managed instance (config.GitLab.BaseURL).
//
// # Auth model
//
// The adapter uses one project or group access token with the api scope,
// sent as PRIVATE-TOKEN to the REST API v4. The token's bot user is the
// account kōjō acts as: its username is what people mention.
//
// Webhooks are authenticated by the secret token GitLab sends in
// X-Gitlab-Token, compared in constant time before anything is decoded. A
// Forge without a webhook secret rejects every delivery.
//
// # Writes
//
// CreateBranch and CommitFiles refuse any branch that is not kojo/*.
// CommitFiles uses the commits API, one commit with one action per file, so
// no git binary and no repository hook runs in the core. It accepts regular
// files only: modes 100644 and 100755, and no path inside .git. With
// forge.WithExpectedHead it writes only while the branch is at that commit,
// and names each updated or deleted file's last commit (last_commit_id), so
// GitLab refuses the commit when a push in between changed one of them.
//
// # Limitations
//
//   - CloneCredentials cannot return a short-lived or read-only credential:
//     GitLab has no equivalent of an installation token. It returns the
//     configured token itself, which can write. The egress proxy is then the
//     only thing between a sandbox and a push; keep the allowlist of a
//     GitLab skill to what it needs. Expires is the token's own expiry date,
//     or zero when it has none.
//   - Git and the API share one host and want different headers, so
//     CloneCredentials returns two credentials for the same host:
//     Authorization (Basic oauth2:<token>) for git and PRIVATE-TOKEN for the
//     API.
//   - Issues and merge requests are numbered separately in GitLab, but
//     GetIssue, ListComments and Comment take one number. The mark of
//     forge.WithPullRequest in the context says which is meant. Without it
//     the adapter looks for both and returns ErrAmbiguousNumber when both
//     exist, rather than risk a comment on the wrong thread.
//   - GitLab cannot rebase and merge in one call: MergePR accepts merge and
//     squash. It takes a merge request out of draft before merging.
//   - A push payload carries at most 20 commits. Event.ChangedPaths is nil
//     when a push has more, which means "unknown", not "nothing changed".
//   - Required reviews come from approval rules, which only paid tiers
//     have. RequiredChecks is ["pipeline"] when the project only merges
//     with a successful pipeline.
//   - ListRepos does not fill RepoInfo.HeadSHA. GetRepo does.
//   - GitLab's list of merge requests has no diff_refs, so ListPullRequests
//     leaves BaseSHA empty unless ListPullRequestsOptions.WithBaseSHA is
//     set, which costs one more request per merge request. GetPR fills it.
//     BaseSHA is diff_refs.base_sha, the merge base of the latest diff
//     version. MergeCommitSHA is merge_commit_sha, else squash_commit_sha,
//     else, for a fast-forward without squashing, sha (the head).
//   - Mentions inside quoted text or code blocks count as mentions.
package gitlab
