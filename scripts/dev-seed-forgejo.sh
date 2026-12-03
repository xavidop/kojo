#!/usr/bin/env bash
# Seeds the throwaway Forgejo of the development stacks (scripts/dev-sbx.sh and
# scripts/dev-kind.sh call it). After it ran, Forgejo has:
#   - the maintainer $FORGEJO_ADMIN_USER, an admin, who owns the demo
#     repository and is the person who asks kōjō for work;
#   - the bot $FORGEJO_BOT_USER, the account kōjō acts as, an admin of the
#     repository (Forgejo lets only those ask for other users' permissions). People mention it: "@kojo-bot fix this";
#   - the repository <maintainer>/demo: a small POSIX sh program with a real
#     bug, a test script and an AGENTS.md;
#   - an open issue that reports the bug, for kōjō to work on;
#   - a webhook that delivers the repository's events to kōjō.
# Run it again at any time: what exists is kept, and only the tokens are new.
#
#   scripts/dev-seed-forgejo.sh <webhook-url>
#
# <webhook-url> is kōjō's Forgejo webhook endpoint as Forgejo reaches it, for
# example http://kojo:8080/webhooks/forgejo.
#
# The script prints two lines on stdout and nothing else there; what it does
# goes to stderr:
#   FORGEJO_TOKEN=...              the bot's access token (forges.forgejo.token)
#   FORGEJO_MAINTAINER_TOKEN=...   the maintainer's, for tests that act as a person
#
# Everything runs inside the Forgejo container (its CLI and its curl), so the
# script needs no published port:
#   FORGEJO_EXEC             the command that runs a command in the container,
#                            such as "docker compose exec -T forgejo" or
#                            "kubectl -n kojo exec deploy/forgejo --"
#   FORGEJO_ADMIN_USER       the maintainer's name
#   FORGEJO_ADMIN_PASSWORD   and password
#   FORGEJO_BOT_USER         the bot's name
#   FORGEJO_BOT_PASSWORD     and password
#   FORGEJO_WEBHOOK_SECRET   signs the deliveries (forges.forgejo.webhook_secret)
set -euo pipefail

log() { echo "seed-forgejo: $*" >&2; }
die() { log "$*"; exit 1; }

[ $# -eq 1 ] || die "usage: dev-seed-forgejo.sh <webhook-url>"
webhook_url="$1"
: "${FORGEJO_EXEC:?set FORGEJO_EXEC to the command that runs a command in the Forgejo container}"
: "${FORGEJO_ADMIN_USER:?FORGEJO_ADMIN_USER is not set}"
: "${FORGEJO_ADMIN_PASSWORD:?FORGEJO_ADMIN_PASSWORD is not set}"
: "${FORGEJO_BOT_USER:?FORGEJO_BOT_USER is not set}"
: "${FORGEJO_BOT_PASSWORD:?FORGEJO_BOT_PASSWORD is not set}"
: "${FORGEJO_WEBHOOK_SECRET:?FORGEJO_WEBHOOK_SECRET is not set}"
command -v jq >/dev/null || die "jq is not installed"

user="$FORGEJO_ADMIN_USER"
bot="$FORGEJO_BOT_USER"
repo=demo
api=http://127.0.0.1:3000/api/v1

# in_forgejo <command...>: runs it in the container. FORGEJO_EXEC is a command
# with its arguments, split on spaces on purpose.
in_forgejo() {
	# shellcheck disable=SC2086
	$FORGEJO_EXEC "$@"
}

# call <METHOD> <path> [json]: an API call as the maintainer. Prints the
# response body, then the HTTP status on a line of its own.
token=""
call() {
	local method="$1" path="$2" body="${3:-}"
	local args=(curl -sS -X "$method" -H "Authorization: token $token" -H "Accept: application/json" -w '\n%{http_code}')
	if [ -n "$body" ]; then
		args+=(-H "Content-Type: application/json" --data-binary "$body")
	fi
	in_forgejo "${args[@]}" "$api$path"
}
status() { tail -n 1 <<<"$1"; }
body() { sed '$d' <<<"$1"; }

log "waiting for Forgejo"
for _ in $(seq 1 60); do
	if in_forgejo curl -fsS -o /dev/null http://127.0.0.1:3000/api/healthz 2>/dev/null; then ready=1; break; fi
	sleep 2
done
[ "${ready:-}" = 1 ] || die "Forgejo did not answer /api/healthz"

# ensure_user <name> <password> [--admin]
ensure_user() {
	if in_forgejo forgejo admin user list 2>/dev/null | awk '{print $2}' | grep -qx "$1"; then
		log "user $1 exists"
	else
		log "create user $1"
		in_forgejo forgejo admin user create "${@:3}" --username "$1" --password "$2" \
			--email "$1@kojo.invalid" --must-change-password=false >&2
	fi
}
# new_token <name>: tokens cannot be read back, so each run makes one under a
# new name.
new_token() {
	in_forgejo forgejo admin user generate-access-token --username "$1" \
		--token-name "kojo-dev-$(date +%s)-$RANDOM" --scopes all --raw | tr -d '\r\n'
}

ensure_user "$user" "$FORGEJO_ADMIN_PASSWORD" --admin
ensure_user "$bot" "$FORGEJO_BOT_PASSWORD"
log "create the access tokens"
token="$(new_token "$user")"
bot_token="$(new_token "$bot")"
[ -n "$token" ] && [ -n "$bot_token" ] || die "Forgejo returned no token"

out="$(call GET "/repos/$user/$repo")"
if [ "$(status "$out")" = 200 ]; then
	log "repository $user/$repo exists"
else
	log "create repository $user/$repo"
	out="$(call POST /user/repos "$(jq -nc --arg name "$repo" \
		'{name: $name, description: "A small POSIX sh program with a bug, for the kōjō dev stack.", auto_init: true, default_branch: "main", private: false}')")"
	[ "$(status "$out")" = 201 ] || die "create repository: HTTP $(status "$out"): $(body "$out")"

	# The program: mean divides by the number of arguments, so it crashes on
	# none ("division by zero") instead of printing 0, and no test covers that
	# case. The issue below reports it. Everything is POSIX sh: the sandbox
	# of the dev stack has sh and git and nothing else.
	b64() { base64 | tr -d '\n'; }
	mean="$(b64 <<'SH'
#!/bin/sh
# mean N...: print the integer mean of the numbers given as arguments.
sum=0
for n in "$@"; do
  sum=$((sum + n))
done
echo $((sum / $#))
SH
	)"
	test="$(b64 <<'SH'
#!/bin/sh
# Each case: the expected mean, then the numbers.
fail=0
check() {
  want=$1
  shift
  got=$(sh lib/mean.sh "$@" 2>&1)
  if [ "$got" != "$want" ]; then
    echo "mean $*: expected $want, got $got"
    fail=1
  fi
}
check 2 1 2 3
check 5 5
check 3 2 4
exit $fail
SH
	)"
	agents="$(b64 <<'MD'
# demo

A tiny statistics helper in POSIX shell.

- Run the tests with `sh tests/mean_test.sh`. They must pass before a change is done.
- A bug fix comes with a test case that fails without it.
- Keep to POSIX sh: no bashisms.
MD
	)"
	out="$(call POST "/repos/$user/$repo/contents" "$(jq -nc --arg mean "$mean" --arg test "$test" --arg agents "$agents" \
		'{branch: "main", message: "Add mean", files: [
			{operation: "create", path: "lib/mean.sh", content: $mean},
			{operation: "create", path: "tests/mean_test.sh", content: $test},
			{operation: "create", path: "AGENTS.md", content: $agents}]}')")"
	[ "$(status "$out")" = 201 ] || die "add files: HTTP $(status "$out"): $(body "$out")"
fi

# The bot pushes kojo/* branches and opens pull requests, and before it acts
# on a mention it asks Forgejo for the permission of the person who wrote it.
# Forgejo answers that question to repository admins only.
out="$(call PUT "/repos/$user/$repo/collaborators/$bot" '{"permission": "admin"}')"
[ "$(status "$out")" = 204 ] || die "add $bot as a collaborator: HTTP $(status "$out"): $(body "$out")"

# kōjō only works on repositories whose default branch is protected: its
# changes arrive as pull requests, never as pushes to main.
out="$(call GET "/repos/$user/$repo/branch_protections")"
[ "$(status "$out")" = 200 ] || die "list branch protections: HTTP $(status "$out"): $(body "$out")"
if body "$out" | jq -e 'any(.[]; (.rule_name // .branch_name) == "main")' >/dev/null; then
	log "main is protected"
else
	log "protect main"
	out="$(call POST "/repos/$user/$repo/branch_protections" '{"rule_name": "main", "enable_push": false, "required_approvals": 0}')"
	[ "$(status "$out")" = 201 ] || die "protect main: HTTP $(status "$out"): $(body "$out")"
fi

title="mean crashes when it gets no numbers"
out="$(call GET "/repos/$user/$repo/issues?state=all&type=issues")"
[ "$(status "$out")" = 200 ] || die "list issues: HTTP $(status "$out"): $(body "$out")"
if body "$out" | jq -e --arg t "$title" 'any(.[]; .title == $t)' >/dev/null; then
	log "the issue exists"
else
	log "open the issue"
	out="$(call POST "/repos/$user/$repo/issues" "$(jq -nc --arg t "$title" \
		'{title: $t, body: "`sh lib/mean.sh` with no arguments fails with a division by zero instead of printing a number.\n\nExpected: `0` when there is nothing to average.\n\nTo reproduce: run `sh lib/mean.sh` and look at the output and the exit status."}')")"
	[ "$(status "$out")" = 201 ] || die "open issue: HTTP $(status "$out"): $(body "$out")"
fi

out="$(call GET "/repos/$user/$repo/hooks")"
[ "$(status "$out")" = 200 ] || die "list webhooks: HTTP $(status "$out"): $(body "$out")"
if body "$out" | jq -e --arg u "$webhook_url" 'any(.[]; .config.url == $u)' >/dev/null; then
	log "the webhook to $webhook_url exists"
else
	log "create the webhook to $webhook_url"
	out="$(call POST "/repos/$user/$repo/hooks" "$(jq -nc --arg u "$webhook_url" --arg s "$FORGEJO_WEBHOOK_SECRET" \
		'{type: "forgejo", active: true, events: ["issues", "issue_comment", "pull_request", "pull_request_comment", "pull_request_review_approved", "pull_request_review_rejected", "pull_request_review_comment", "pull_request_sync", "push"],
		  config: {url: $u, content_type: "json", secret: $s}}')")"
	[ "$(status "$out")" = 201 ] || die "create webhook: HTTP $(status "$out"): $(body "$out")"
fi

log "done: $user/$repo is ready, and $bot administers it"
printf 'FORGEJO_TOKEN=%s\nFORGEJO_MAINTAINER_TOKEN=%s\n' "$bot_token" "$token"
