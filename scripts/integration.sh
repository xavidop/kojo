#!/usr/bin/env bash
# Runs the suites behind //go:build integration (make integration):
#
#   go test -tags integration ./...
#
# The Postgres store suite reads KOJO_TEST_DATABASE_URL. When it is not set,
# this script starts a throwaway Postgres with pgvector (the image the chart
# and the compose file pin) on a free local port, points the variable at it,
# and removes the container afterwards. Set KOJO_TEST_DATABASE_URL yourself to
# run against another database.
#
# The driver conformance suite picks its driver from KOJO_CONFORMANCE_DRIVER
# (docker, k8s or sbx); `make conformance DRIVER=...` sets it. It is not set
# here, so that suite's real drivers skip themselves unless you export it.
#
#   scripts/integration.sh [go test arguments...]   (default: ./...)
#
# Needs go, and docker unless KOJO_TEST_DATABASE_URL is set.
set -euo pipefail
cd "$(dirname "$0")/.."

# The same image as charts/kojo/values.yaml and deploy/compose/docker-compose.yml.
pg_image="${KOJO_TEST_POSTGRES_IMAGE:-pgvector/pgvector:0.8.7-pg17@sha256:b513c48566e4777cd3370451400000c78eda6a08131d68f4c31d4a76f27bd8fd}"
container=""

die() { echo "integration: $*" >&2; exit 1; }
cleanup() {
	if [ -n "$container" ]; then docker rm -f "$container" >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

command -v go >/dev/null || die "go is not installed"

if [ -z "${KOJO_TEST_DATABASE_URL:-}" ]; then
	command -v docker >/dev/null || die "docker is not installed (or set KOJO_TEST_DATABASE_URL)"
	docker info >/dev/null 2>&1 || die "the Docker daemon is not running (or set KOJO_TEST_DATABASE_URL)"
	container="kojo-integration-$$"
	echo "==> start $pg_image"
	# -p 127.0.0.1::5432 lets Docker pick a free port on loopback.
	docker run -d --rm --name "$container" \
		-e POSTGRES_USER=kojo -e POSTGRES_PASSWORD=kojo -e POSTGRES_DB=kojo_test \
		-p 127.0.0.1::5432 "$pg_image" >/dev/null
	port="$(docker port "$container" 5432/tcp | sed -n '1s/.*://p')"
	[ -n "$port" ] || die "could not read the published port of $container"
	ready=false
	for _ in $(seq 1 60); do
		# The image restarts Postgres once after initdb, so check from inside
		# over TCP, which only the final server answers.
		if docker exec "$container" pg_isready -h 127.0.0.1 -U kojo -d kojo_test >/dev/null 2>&1; then
			ready=true
			break
		fi
		sleep 1
	done
	$ready || { docker logs "$container" >&2 || true; die "Postgres did not become ready"; }
	docker exec "$container" psql -U kojo -d kojo_test -qc 'CREATE EXTENSION IF NOT EXISTS vector' >/dev/null
	export KOJO_TEST_DATABASE_URL="postgres://kojo:kojo@127.0.0.1:$port/kojo_test?sslmode=disable"
fi

[ $# -gt 0 ] || set -- ./...
echo "==> go test -tags integration $*"
go test -tags integration -count=1 -timeout 30m "$@"
