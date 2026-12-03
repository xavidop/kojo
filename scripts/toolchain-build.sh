#!/usr/bin/env bash
# Builds the toolchain image locally (make toolchain) and checks it: the
# default image of a sandbox, ghcr.io/xavidop/kojo-toolchain
# (deploy/toolchain/Dockerfile).
#
#   scripts/toolchain-build.sh [image]        build for the Docker daemon's
#                                             architecture and smoke-test it
#   scripts/toolchain-build.sh --test image   only smoke-test an image
#
# The smoke test runs in the image, as the user a sandbox runs as, and fails
# when something a driver or a built-in skill relies on is missing:
#   - the commands every sandbox driver calls;
#   - the toolchains: git, make, cc, jq, rg, python3 with pip and venv, node
#     and npm, go;
#   - the user: `agent`, uid 1000, not root, with a /workspace it can write.
set -euo pipefail
cd "$(dirname "$0")/.."

die() { echo "toolchain: $*" >&2; exit 1; }
command -v docker >/dev/null || die "docker is not installed"

build=true
if [ "${1:-}" = --test ]; then
	build=false
	shift
	[ $# -eq 1 ] || die "usage: toolchain-build.sh --test <image>"
fi
image="${1:-ghcr.io/xavidop/kojo-toolchain:dev}"

if $build; then
	arch="${ARCH:-$(docker version --format '{{.Server.Arch}}')}"
	echo "==> docker buildx build $image (linux/$arch)"
	docker buildx build --load --platform "linux/$arch" -t "$image" deploy/toolchain
fi

echo "==> smoke test $image"
docker run --rm "$image" sh -eu -c '
	# What every sandbox driver runs in a sandbox.
	for c in sh bash sleep true id chown tar tr grep sed cut kill env chmod git; do
		command -v "$c" >/dev/null || { echo "missing command: $c" >&2; exit 1; }
	done
	# The toolchains.
	for c in curl wget make cc gcc jq rg python3 pip3 node npm go docker; do
		command -v "$c" >/dev/null || { echo "missing tool: $c" >&2; exit 1; }
	done
	# The Docker client and its plugins; the daemon comes from the driver.
	docker --version >/dev/null && docker buildx version >/dev/null && docker compose version >/dev/null \
		|| { echo "the docker client, buildx or compose does not run" >&2; exit 1; }
	[ -r /etc/ssl/certs/ca-certificates.crt ] || { echo "no CA certificates" >&2; exit 1; }

	# The user.
	[ "$(id -u)" = 1000 ] || { echo "the image runs as uid $(id -u), not 1000" >&2; exit 1; }
	[ "$(id -un)" = agent ] || { echo "uid 1000 is $(id -un), not agent" >&2; exit 1; }
	[ "$(pwd)" = /workspace ] || { echo "the working directory is $(pwd), not /workspace" >&2; exit 1; }
	touch /workspace/.probe && rm /workspace/.probe || { echo "/workspace is not writable by agent" >&2; exit 1; }

	# The toolchains work, not just exist.
	cd "$(mktemp -d)"
	git init -q . && git -c user.name=t -c user.email=t@t.invalid commit -q --allow-empty -m probe
	printf "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"go ok\") }\n" > main.go
	go run main.go
	node -e "console.log(\"node ok\")"
	python3 -m venv venv && ./venv/bin/python -c "print(\"python venv ok\")"
	printf "int main(void){return 0;}\n" > t.c && cc -o t t.c && ./t && echo "cc ok"
	echo "{\"jq\":\"ok\"}" | jq -r .jq | grep -q ok && echo "jq ok"
	echo "versions: $(go version | cut -d" " -f3), node $(node --version), npm $(npm --version), $(python3 --version), $(git --version), $(docker --version | cut -d, -f1)"
'
echo "toolchain: $image passed"
