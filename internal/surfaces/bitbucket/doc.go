// Package bitbucket is the forge adapter for Bitbucket Cloud
// (api.bitbucket.org/2.0). Bitbucket Data Center has another API and is
// not covered.
//
// # Auth model
//
// The adapter uses one API token with scopes of a dedicated Atlassian
// account, sent as "Authorization: Bearer <token>". That account is the
// bot: people mention it, it authors kōjō's pull requests and comments, and
// it is a member of the configured workspace. App passwords are retired
// (Atlassian stopped their creation in September 2025 and scheduled their
// removal for July 2026). A repository access token reaches one repository
// only, and
// workspace and project access tokens need the Premium plan; none of the
// three is an account people can mention. The token needs the scopes
// read:user, read:repository, write:repository, admin:repository,
// read:pullrequest, write:pullrequest and read:pipeline (all
// ":bitbucket").
//
// Accounts have no login on Bitbucket. The adapter names an account by its
// Atlassian account ID (account_id), which is what a mention carries in a
// comment's raw text (@{account_id}), and by its UUID where it has none.
// BotLogin, Event.Actor and every Author are such IDs, and Permission takes
// one.
//
// Webhooks are verified with X-Hub-Signature, "sha256=" and the hex
// HMAC-SHA256 of the body under the webhook's secret, in constant time,
// before anything is decoded. A Forge without a webhook secret rejects
// every delivery. X-Request-UUID is the delivery ID.
//
// # What each method relies on
//
//   - GetRepo: GET /repositories/{workspace}/{repo} (mainbranch, is_private,
//     the https clone link without the user name the API puts in it) and
//     GET .../refs/branches/{name} for the head. ListRepos: GET
//     /repositories/{workspace}, without HeadSHA.
//   - GetIssue, ListComments and Comment take a pull request's number (see
//     Issues below). ListComments and ListReviewComments read GET
//     .../pullrequests/{id}/comments, without deleted and unpublished
//     comments: those without an inline position are the conversation,
//     those with one (path, to, from) the review.
//   - GetPR and ListPullRequests read .../pullrequests. Bitbucket names a
//     pull request's commits by abbreviated hashes, so the adapter expands
//     each through GET .../commit/{hash}, one request per commit it has not
//     seen before. HeadSHA is source.commit, the source branch's head as
//     Bitbucket last recorded it for the pull request. BaseSHA is
//     destination.commit, which Bitbucket documents as the destination
//     branch's head; it is not the merge base. MergeCommitSHA is
//     merge_commit, the commit the merge made (for a fast-forward, the head
//     as it landed). ListPullRequests fills BaseSHA and MergeCommitSHA only
//     with ListPullRequestsOptions.WithBaseSHA. Bitbucket keeps no merge
//     time: MergedAt is updated_on, which is later than the merge when the
//     pull request changed after it. State closed is DECLINED or
//     SUPERSEDED. The list is filtered by state and by updated_on and
//     sorted by -updated_on on the forge, and follows each page's next
//     link, which must stay on the API's origin.
//   - GetPRDiff: GET .../pullrequests/{id}/diff, which redirects to the
//     diff of the commits it compares.
//   - GetFile and ListFiles resolve a branch or tag to its commit first
//     and read GET .../src/{commit}/{path}. ListFiles lists eight levels of
//     directories per request (max_depth), and one level at a time where
//     Bitbucket times out (555).
//   - Permission: GET /workspaces/{workspace}/permissions/repositories/{repo}
//     filtered by account, the effective permission (direct or through a
//     group): admin, write or read. Bitbucket answers it only to a
//     repository administrator, so the bot account must administer every
//     enabled repository.
//   - BranchProtection: GET .../branch-restrictions, matched by glob or by
//     branch type (GET .../effective-branching-model). Protected is set when
//     any restriction applies. Required approvals and passing builds are
//     reported only where an enforce_merge_checks restriction applies
//     (Premium); elsewhere a merge check warns and does not block.
//     Bitbucket counts passing builds rather than naming checks, so
//     RequiredChecks is one entry such as "2 passing builds".
//   - ChecksStatus and CheckRuns: GET .../commit/{sha}/statuses (Bitbucket
//     Pipelines reports there too). FAILED and STOPPED are failures,
//     INPROGRESS pending. CheckRuns adds, for each failed Pipelines run of
//     the commit (GET .../pipelines?target.commit.hash=), each failed step
//     with the end of its log (a Range request to the step's log). A failed
//     run is therefore listed twice: its status, and its failed steps.
//   - CreateBranch: POST .../refs/branches.
//   - CommitFiles: POST .../src, multipart: message, branch, parents (the
//     branch head read just before), each file as a file field named by
//     its path with x-attributes="executable" for mode 100755, each deleted
//     path in a files field. Bitbucket answers 409 when parents is no
//     longer the branch's head, so a push in between is never overwritten;
//     with forge.WithExpectedHead that is forge.ErrHeadMoved. The new
//     commit is taken from the answer's Location header, or else from the
//     branch, whose head must be a child of the parent.
//   - OpenPR: POST .../pullrequests with draft. UpdatePR: GET then PUT
//     .../pullrequests/{id} with the title, the description, the reviewers
//     and the draft state, since a PUT that leaves the reviewers out has
//     been reported to drop them.
//   - MergePR: POST .../pullrequests/{id}/merge with merge_strategy
//     merge_commit, squash or rebase_fast_forward (rebase), which must be
//     among the destination's merge_strategies. A 202 (a long merge, or a
//     merge queue) is followed through the task in its Location for up to
//     two minutes.
//
// # Issues
//
// Bitbucket Cloud's issue tracker was optional per repository, and
// Atlassian removed it, from the web and from the API, in August 2026.
// Issues live in another tracker. ListIssues returns ErrNoIssues; GetIssue,
// ListComments and Comment treat a number as a pull request, and return
// forge.ErrNotFound for one marked as an issue (forge.WithPullRequest).
// Issue webhook events are ignored.
//
// # Webhook events
//
//   - pullrequest:comment_created: a mention of the bot is EventMention; a
//     comment with an inline position EventPRReviewComment (Path, Line); any
//     other EventPRComment.
//   - pullrequest:created: EventPROpened, or EventMention when the
//     description mentions the bot. pullrequest:push ("when a pull request
//     is pushed", whose payload Bitbucket does not document: the adapter
//     reads actor, pullrequest and repository from it, as from the other
//     pull request events): EventPRUpdated.
//   - pullrequest:fulfilled and pullrequest:rejected: EventPRClosed, Merged
//     for the first.
//   - repo:push: EventPush for the branch it moved.
//   - repo:commit_status_created and repo:commit_status_updated with state
//     FAILED: EventCheckFailed, with the status's refname as Ref and the
//     commit from its commit link as SHA.
//
// Everything else is forge.ErrIgnored, pullrequest:updated included: its
// payload does not say what changed, so a pull request marked ready is
// not reported, and new commits come as pullrequest:push. Approvals and
// requests for changes carry no text, and a review without text is not
// reported.
//
// # Writes
//
// CreateBranch refuses any branch that is not kojo/*. CommitFiles also
// writes the source branch of a person's open pull request in the same
// repository, when the context names that pull request and an expected
// head: it reads the pull request first and refuses (forge.ErrBranchRefused)
// unless it is open, its source is exactly that branch, it is not from a
// fork, and the branch is not the main branch. Pull requests have no labels,
// so LabelAddedBy is always empty.
// CommitFiles accepts regular files only, modes 100644 and 100755, no path
// inside .git, and no path with a double quote or a backslash.
//
// # Limitations
//
//   - CloneCredentials cannot return a short-lived or read-only credential:
//     an API token belongs to an account and is created by a person, and
//     Bitbucket has no installation token. It returns the configured token
//     itself, which can write, for bitbucket.org (Basic, with the user name
//     x-bitbucket-api-token-auth that Bitbucket documents for git) and for
//     the API host (Bearer). The proxy sets them only on requests that
//     cannot write. Expires is zero: the API does not tell a token's
//     expiry.
//   - Bitbucket's merge endpoint takes no expected head commit: MergePR
//     compares the head right before it merges, and a push in the moment
//     between is merged with it and logged as an error.
//   - The merge body's required type field is sent as "pullrequest";
//     Bitbucket's schema requires the field without naming a value.
//   - The answer of POST .../src is documented only as 201.
//   - A push payload names no files: Event.ChangedPaths is always nil,
//     which means unknown.
//   - Expanding abbreviated hashes costs requests, and an API token's
//     requests to repository data are rate limited (1,000 an hour).
//   - The bot account must administer each enabled repository (Permission,
//     BranchProtection).
//   - Mentions inside quoted text or code blocks count as mentions.
package bitbucket
