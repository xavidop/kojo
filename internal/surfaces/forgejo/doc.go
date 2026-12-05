// Package forgejo is the forge adapter for Forgejo and Gitea, which share
// one API (config.Forgejo.BaseURL is the instance root).
//
// # Auth model
//
// The adapter uses one access token of a dedicated bot user, sent as
// "Authorization: token <t>" to the API v1. That user's login is what people
// mention. The bot needs write access to the repositories it works on, and
// has to be an administrator of a repository for Permission to work: the
// forge only tells repository administrators what access other users have.
//
// Webhooks are verified with the hex HMAC-SHA256 of the body in
// X-Forgejo-Signature (or X-Gitea-Signature), in constant time, before
// anything is decoded. A Forge without a webhook secret rejects every
// delivery.
//
// # Writes
//
// CreateBranch refuses any branch that is not kojo/*. CommitFiles also
// writes the head branch of a person's open pull request in the same
// repository, when the context names that pull request and an expected
// head: it reads the pull request first and refuses (forge.ErrBranchRefused)
// unless it is open, its head is exactly that branch, it is not from a fork,
// and the branch is not the default branch.
// CommitFiles uses the contents API, so no git binary and no repository hook
// runs in the core: one commit for all files through the "change files"
// endpoint, or one commit per file on a server too old to have it (Gitea
// before 1.20). It accepts regular files only and no path inside .git.
// With forge.WithExpectedHead it writes only while the branch is at that
// commit, and replaces the blobs of that commit, so the forge refuses the
// commit when a push in between changed one of the files.
//
// # Limitations
//
//   - CloneCredentials cannot return a short-lived or read-only credential:
//     the forge has no equivalent of an installation token. It returns the
//     configured token itself, which can write and does not expire (Expires
//     is zero). The egress proxy is then the only thing between a sandbox
//     and a push; keep the allowlist of a Forgejo skill to what it needs.
//     Git and the API are one host and both accept Basic auth, so it is one
//     credential.
//   - The contents API cannot set a file mode. CommitFiles refuses to create
//     a file with mode 100755 rather than commit it without the executable
//     bit; an updated file keeps the mode it has.
//   - A push payload carries only a few commits (five by default).
//     Event.ChangedPaths is nil when a push has more, which means "unknown",
//     not "nothing changed".
//   - Failed checks arrive as a "status" delivery (Gitea 1.24 and later), a
//     "workflow_run" delivery (Gitea 1.25 and later) or an
//     "action_run_failure" delivery (Forgejo). Older servers send nothing
//     for a failed check.
//   - ListRepos does not fill RepoInfo.HeadSHA. GetRepo does.
//   - ListPullRequests reads GET /pulls with sort=recentupdate. That list
//     has no since filter, so the pages stop at the first pull request
//     updated before it, and no merged state, so closed and merged are its
//     "closed" told apart by "merged". BaseSHA is merge_base, the merge base
//     the forge last computed; base.sha is the base branch's head at the
//     time of the call and is not used. MergeCommitSHA is merge_commit_sha:
//     what the merge put on the base branch (the head for a fast-forward).
//   - Mentions inside quoted text or code blocks count as mentions.
//   - MergePR takes a pull request out of draft (the "WIP:" title prefix)
//     before it merges it.
package forgejo
