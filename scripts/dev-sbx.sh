#!/usr/bin/env bash
# The local stack of `make dev-sbx`: kōjō with Postgres, a throwaway Forgejo,
# the Slack mock and mock models. No cloud account, no API key
# (deploy/compose/docker-compose.yml + docker-compose.dev.yml).
#
#   scripts/dev-sbx.sh             start the stack
#   scripts/dev-sbx.sh --docker    start it all in compose, on the docker sandbox driver
#   scripts/dev-sbx.sh --down      stop it and delete its volumes
#
# Where kōjō runs depends on the sandbox driver:
#
#   sbx      Docker Sandboxes: one microVM per session. The sbx CLI talks to
#            the sandboxd of the host, so kōjō must run on the host too. The
#            script starts Postgres, Forgejo and the Slack mock in compose and
#            runs bin/kojo serve on your machine, in the foreground (Ctrl-C
#            stops kōjō; the services keep running until --down). This is the
#            default when sbx is installed. It needs `sbx login` and
#            `sbx policy init deny-all` once.
#   docker   With --docker, or when sbx is not installed: everything runs in
#            compose. Sandboxes are plain containers started through the
#            Docker socket, on an internal network where the only thing they
#            can reach is the kojo-proxy service. They share the host's
#            kernel: fine to develop kōjō, not an isolation boundary. This is
#            the mode CI and `make e2e` use.
#
# Either way kōjō ends up on http://localhost:8080, Forgejo on :3000, the
# Slack mock on :8090, the fake Sentry API on :8092, and the repository
# <maintainer>/demo is enabled in kōjō: comment "@kojo-bot fix this" on its
# issue and watch the session.
# Model calls are answered from testdata/recordings/dev; KOJO_LIVE_MODELS=1
# calls the real providers instead: export their API keys first when kōjō
# runs on the host (sbx mode); in --docker mode put them in
# deploy/compose/.env.dev, which the kojo container reads.
#
# The script writes .kojo/e2e.env: where the stack is and the tokens to use
# it, which is what `make e2e` reads. That includes the Sentry client secret
# kōjō checks alert deliveries with, which the script generates at every
# start: a throwaway value of this stack, never a real Sentry secret.
#
# deploy/compose/.env.dev, which the script writes anew at every start, also
# keeps the key kōjō seals the logins of MCP servers with (KOJO_SECRETS_KEY):
# made at the first start and kept until --down, which deletes the database
# the logins are in. The script never prints it. In the docker mode only the
# kojo container gets it: docker-compose.dev.yml gives kojo-proxy, which reads
# .env.dev too, a placeholder in its place.
#
# Needs docker (running), curl and jq; go for the sbx mode and to build the image.
set -euo pipefail
cd "$(dirname "$0")/.."
root="$PWD"
compose_dir="$root/deploy/compose"
generated="$compose_dir/.env.dev"
e2e_env="$root/.kojo/e2e.env"
# Where the sbx driver of this stack keeps its kits and sandbox state, so
# --down can find what it left in Docker Sandboxes.
sbx_kits="$root/.kojo/dev-sbx-kits"

die() { echo "dev-sbx: $*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "$1 is not installed: $2"; }
usage() { sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;p;}' "$0"; }

mode=auto
case "${1:-}" in
	"") ;;
	--docker) mode=docker ;;
	--down) mode=down ;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown argument: $1" ;;
esac
[ $# -le 1 ] || die "expected at most one argument"

need docker "https://docs.docker.com/get-docker/"
docker info >/dev/null 2>&1 || die "the Docker daemon is not running"

# The generated file must exist before compose reads it.
[ -f "$generated" ] || : >"$generated"

# write_generated writes .env.dev anew: the lines in $1, then the key kōjō
# seals the logins of MCP servers with (secrets.key), which it sets in
# secrets_key. Unlike the lines, that key is made once per stack and kept: it
# is read from the file before the file is written, and made (32 random bytes
# in hex) only when the file has none, because a new key would leave every
# login stored in the stack's Postgres unreadable. --down deletes both. Only
# the owner reads the file, and nothing here prints the key.
write_generated() {
	secrets_key="$(sed -n 's/^KOJO_SECRETS_KEY=//p' "$generated" | tail -n 1)"
	if [ -z "$secrets_key" ]; then
		secrets_key="$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')"
		[ ${#secrets_key} -eq 64 ] || die "could not generate the secrets key"
	fi
	chmod 600 "$generated"
	printf '%s\nKOJO_SECRETS_KEY=%s\n' "$1" "$secrets_key" >"$generated"
}

dc() {
	docker compose --project-directory "$compose_dir" \
		--env-file "$compose_dir/dev.env" --env-file "$generated" \
		-f "$compose_dir/docker-compose.yml" -f "$compose_dir/docker-compose.dev.yml" "$@"
}

if [ "$mode" = down ]; then
	echo "==> stop the stack and delete its volumes"
	dc down --volumes --remove-orphans
	# Sandboxes are siblings of the stack, not part of it: remove the ones the
	# docker driver left on this stack's sandbox network, and their volumes.
	# The filter leaves the sandboxes of any other kōjō on this machine alone.
	left="$(docker ps -aq --filter label=kojo.network=kojo-dev-sandbox)"
	# shellcheck disable=SC2086
	[ -z "$left" ] || docker rm -f $left >/dev/null
	left="$(docker volume ls -q --filter label=kojo.network=kojo-dev-sandbox)"
	# shellcheck disable=SC2086
	[ -z "$left" ] || docker volume rm -f $left >/dev/null
	# The sbx mode: the sandboxes a stopped kōjō did not get to remove, and
	# the image sbx keeps for every kit it built (several hundred megabytes
	# each; kōjō's reaper removes them only after a day without use). Only
	# what this stack's kits directory names is touched.
	if [ -d "$sbx_kits" ] && command -v sbx >/dev/null 2>&1 && command -v jq >/dev/null 2>&1; then
		for state in "$sbx_kits"/.state/*.json; do
			[ -f "$state" ] || continue
			sbx --no-input rm --force "$(basename "$state" .json)" >/dev/null 2>&1 || true
		done
		templates="$(sbx --no-input template ls --json 2>/dev/null || echo '[]')"
		for kit in "$sbx_kits"/kojo-*/; do
			[ -d "$kit" ] || continue
			# Both names of the kit's image: the build's, and the one
			# `sbx create` adds for the same image ID.
			jq -r --arg kit "$(basename "$kit")-" '
				[.[] | select((.repository | endswith("/sbx-kit-src")) and (.tag | startswith($kit))) | .id] as $ids
				| .[] | select(.id as $id | $ids | index($id))
				| select(.repository | test("/(sbx-kit-src|sandbox-kit-assembled)$"))
				| "\(.repository):\(.tag)"' <<<"$templates" |
				while read -r ref; do sbx --no-input template rm --force "$ref" >/dev/null 2>&1 || true; done
		done
	fi
	rm -rf "$sbx_kits"
	rm -f "$generated" "$e2e_env"
	exit 0
fi

need curl "https://curl.se/"
need jq "https://jqlang.org/download/"
if [ "$mode" = auto ]; then
	if command -v sbx >/dev/null 2>&1; then
		mode=sbx
	else
		mode=docker
		echo "dev-sbx: sbx is not installed, so sandboxes will be plain containers (the docker driver)." >&2
		echo "dev-sbx: install Docker Sandboxes for microVM sandboxes: https://docs.docker.com/ai/sandboxes/install/" >&2
	fi
fi

set -a
# shellcheck source-path=SCRIPTDIR source=../deploy/compose/dev.env
. "$compose_dir/dev.env"
set +a

kojo_url="http://localhost:${KOJO_DEV_PORT:-8080}"
forgejo_url="http://localhost:${KOJO_DEV_FORGEJO_PORT:-3000}"
slackmock_url="http://localhost:${KOJO_DEV_SLACKMOCK_PORT:-8090}"
sentrymock_url="http://localhost:${KOJO_DEV_SENTRYMOCK_PORT:-8092}"
repo="forgejo/$FORGEJO_ADMIN_USER/demo"

if [ "$mode" = sbx ]; then
	# kōjō on the host: the services reach it through host.docker.internal,
	# and Forgejo hands out clone URLs the host can resolve.
	export KOJO_DEV_BASE_URL=http://host.docker.internal:8080
	export KOJO_DEV_FORGEJO_ROOT_URL="$forgejo_url/"
else
	export KOJO_DEV_BASE_URL=http://kojo:8080
	export KOJO_DEV_FORGEJO_ROOT_URL=http://forgejo.kojo.internal:3000/
fi

echo "==> start Postgres, Forgejo, the Slack mock and the Sentry mock"
dc up -d --wait postgres forgejo slackmock sentrymock

echo "==> seed Forgejo"
tokens="$(FORGEJO_EXEC="docker compose --project-directory $compose_dir --env-file $compose_dir/dev.env --env-file $generated -f $compose_dir/docker-compose.yml -f $compose_dir/docker-compose.dev.yml exec -T forgejo" \
	bash scripts/dev-seed-forgejo.sh "$KOJO_DEV_BASE_URL/webhooks/forgejo")"
# The secret that signs Sentry's alert deliveries (alerts.sentry.client_secret):
# new at every start, like the Forgejo tokens.
sentry_secret="$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')"
[ ${#sentry_secret} -eq 64 ] || die "could not generate the Sentry client secret"
write_generated "$(printf '%s\nSENTRY_CLIENT_SECRET=%s' "$tokens" "$sentry_secret")"
bot_token="$(sed -n 's/^FORGEJO_TOKEN=//p' <<<"$tokens")"
maintainer_token="$(sed -n 's/^FORGEJO_MAINTAINER_TOKEN=//p' <<<"$tokens")"
[ -n "$bot_token" ] && [ -n "$maintainer_token" ] || die "the seed script printed no tokens"

mkdir -p "$(dirname "$e2e_env")"
cat >"$e2e_env" <<EOF
# Written by scripts/dev-sbx.sh: the running dev stack, for make e2e.
KOJO_E2E_URL=$kojo_url
KOJO_E2E_TOKEN=$KOJO_ADMIN_TOKEN
KOJO_E2E_REPO=$repo
KOJO_E2E_FORGEJO_URL=$forgejo_url
KOJO_E2E_FORGEJO_TOKEN=$maintainer_token
KOJO_E2E_BOT=$FORGEJO_BOT_USER
KOJO_E2E_SLACKMOCK_URL=$slackmock_url
KOJO_E2E_SENTRY_SECRET=$sentry_secret
EOF

# enable_repo: waits for kōjō, then enables the demo repository in it, which
# is a runtime setting (the dashboard's Repositories page does the same).
enable_repo() {
	for _ in $(seq 1 90); do
		if curl -fsS -o /dev/null "$kojo_url/readyz" 2>/dev/null; then ready=1; break; fi
		sleep 2
	done
	[ "${ready:-}" = 1 ] || die "kōjō did not become ready on $kojo_url/readyz"
	curl -fsS -o /dev/null -X PUT "$kojo_url/api/v1/config/object?scope=org&object=repos" \
		-H "Authorization: Bearer $KOJO_ADMIN_TOKEN" -H "Content-Type: application/json" \
		--data-binary "$(jq -nc --arg repo "$repo" '{content: {repos: {($repo): {enabled: true}}}, message: "enable the demo repository of the dev stack"}')" ||
		die "could not enable $repo in kōjō"
	echo "enabled $repo"
	# One developer uses this stack under three names: the dashboard's local
	# admin (dev@localhost), the API token `dev` of the CLI, and the Forgejo
	# account that writes the mentions. Linked, what a session remembers for
	# one of them is under "Mine" in the dashboard's Memory page.
	curl -fsS -o /dev/null -X PUT "$kojo_url/api/v1/config/object?scope=org&object=settings/memory" \
		-H "Authorization: Bearer $KOJO_ADMIN_TOKEN" -H "Content-Type: application/json" \
		--data-binary "$(jq -nc --arg user "$FORGEJO_ADMIN_USER" '{content: {identities: [{email: "dev@localhost", logins: ["token:dev", ("forgejo:" + $user)]}]}, message: "one developer: link the accounts of the dev stack"}')" ||
		die "could not link the dev accounts in kōjō"
}

summary() {
	cat <<EOF

kōjō       $kojo_url   (API token: $KOJO_ADMIN_TOKEN)
Forgejo    $forgejo_url   ($FORGEJO_ADMIN_USER / $FORGEJO_ADMIN_PASSWORD), repository $FORGEJO_ADMIN_USER/demo with one open issue
           comment "@$FORGEJO_BOT_USER fix this" on the issue to start a session
Slack mock $slackmock_url   (POST /mock/mention, GET /mock/messages)
Sentry     $sentrymock_url   (the fake API; alerts go to $kojo_url/webhooks/sentry, signed with SENTRY_CLIENT_SECRET of deploy/compose/.env.dev)
Models     $([ "${KOJO_LIVE_MODELS:-}" = 1 ] && echo "live providers (KOJO_LIVE_MODELS=1)" || echo "recorded responses from testdata/recordings/dev")
Tests      make e2e
Stop       make dev-down
EOF
}

if [ "$mode" = docker ]; then
	echo "==> build ghcr.io/xavidop/kojo:dev"
	bash scripts/docker-build.sh ghcr.io/xavidop/kojo:dev
	echo "==> start kojo-proxy and kōjō (docker sandbox driver)"
	# --force-recreate: the image tag does not change between builds.
	dc up -d --force-recreate kojo-proxy kojo
	enable_repo
	summary
	echo "Logs       docker compose -p kojo logs -f kojo kojo-proxy"
	exit 0
fi

need go "https://go.dev/dl/"
echo "==> build bin/kojo"
make build
export FORGEJO_TOKEN="$bot_token"
export DATABASE_URL="postgres://kojo:$POSTGRES_PASSWORD@127.0.0.1:${POSTGRES_PORT:-5432}/kojo?sslmode=disable"
export KOJO_SANDBOX_DRIVER=sbx
export KOJO_DEV_SBX_KITS="$sbx_kits"
export KOJO_DEV_FORGEJO_URL="$forgejo_url"
export KOJO_DEV_SLACK_API_URL="$slackmock_url/api/"
export KOJO_DEV_SENTRY_URL="$sentrymock_url"
export SENTRY_CLIENT_SECRET="$sentry_secret"
export KOJO_SECRETS_KEY="$secrets_key"
export KOJO_DEV_RECORDINGS="$root/testdata/recordings/dev"
# sbx needs an image that meets its contract (bash, git, an `agent` user with
# uid 1000): the toolchain image, not the bare one of the docker mode.
export KOJO_DEV_SANDBOX_IMAGE="${KOJO_DEV_SANDBOX_IMAGE:-ghcr.io/xavidop/kojo-toolchain:latest}"
echo "==> kojo serve on the host, with the sbx driver (Ctrl-C stops it)"
./bin/kojo serve -f "$compose_dir/kojo.dev.yaml" &
server=$!
trap 'kill -TERM "$server" 2>/dev/null || true' INT TERM
enable_repo
summary
wait "$server"
