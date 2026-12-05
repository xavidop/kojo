// Package github is the forge adapter for GitHub: github.com, GitHub
// Enterprise Cloud with data residency (api.<tenant>.ghe.com) and GitHub
// Enterprise Server (config.GitHub.BaseURL, https://ghe.example.com/api/v3).
//
// # Auth model
//
// kōjō is a GitHub App. The adapter signs a short RS256 JWT with the App's
// private key, finds the installation that covers a repository and trades
// the JWT for an installation token. Installation tokens last about an hour;
// they are cached per installation and renewed five minutes before they
// expire. Every repository call uses the token of that repository's
// installation, so the App's permissions are the upper bound of what the
// core can do.
//
// CloneCredentials asks for a separate token for each call, limited to the
// one repository with contents:read and metadata:read. That token goes to the
// egress proxy and can never push.
//
// Webhooks are verified with the HMAC-SHA256 of the body in
// X-Hub-Signature-256, in constant time, before anything is decoded. A
// Forge without a webhook secret rejects every delivery.
//
// # Writes
//
// CreateBranch refuses any branch that is not kojo/*. CommitFiles also
// writes the head branch of a person's open pull request in the same
// repository, when the context names that pull request and an expected
// head: it reads the pull request first and refuses (forge.ErrBranchRefused)
// unless it is open, its head is exactly that branch, it is not from a fork,
// and the branch is not the default branch.
// CommitFiles uses the Git Data API (blobs, a tree on top of the branch's
// tree, a commit, a non-forced ref update), so no git binary and no
// repository hook runs in the core. It accepts regular files only: modes
// 100644 and 100755, and no path inside .git. With forge.WithExpectedHead
// it writes only while the branch is at that commit; the non-forced ref
// update refuses a push that lands in between.
//
// # Limitations
//
//   - ListRepos does not fill RepoInfo.HeadSHA (it would cost one request per
//     repository). GetRepo does.
//   - ListIssues leaves pull requests out, although GitHub's issue list
//     includes them.
//   - ListPullRequests reads GET /pulls sorted by update, newest first.
//     That list has no since filter, so the pages stop at the first pull
//     request updated before it, and no merged state, so closed and merged
//     are GitHub's "closed" told apart by merged_at. BaseSHA is base.sha;
//     MergeCommitSHA is merge_commit_sha of a merged pull request (GitHub
//     sets it to a test merge commit while one is open, which is dropped).
//   - A push payload carries at most 2048 commits. Event.ChangedPaths is nil
//     for a push at that limit, which means "unknown", not "nothing changed".
//   - A failed check produces both a check_run and a check_suite delivery;
//     both are reported as EventCheckFailed.
//   - Mentions inside quoted text or code blocks count as mentions.
//   - MergePR marks a draft pull request ready for review before it merges
//     it, through the GraphQL API (the REST API cannot do it).
//   - A 403 that GitHub sends for a rate limit is not reported as
//     forge.ErrUnauthorized.
//   - The App has no workflows permission, so GitHub rejects a commit that
//     changes a file under .github/workflows.
package github
