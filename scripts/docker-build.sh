#!/usr/bin/env bash
# Builds the container image locally (make docker), tagged
# ghcr.io/xavidop/kojo:dev unless an image name is given.
#
# The build context in dist/docker has the layout GoReleaser's dockers_v2 gives
# the release build, so the one Dockerfile serves both: the linux binary at
# linux/<arch>/kojo, plus LICENSE, NOTICE and, when they exist, the
# THIRD_PARTY_* notices. <arch> is the Docker daemon's architecture, so the
# image runs natively; set ARCH=amd64 or ARCH=arm64 to build the other one.
#
#   scripts/docker-build.sh [image]
set -euo pipefail
cd "$(dirname "$0")/.."

image="${1:-ghcr.io/xavidop/kojo:dev}"
command -v docker >/dev/null || { echo "docker is not installed" >&2; exit 1; }
[ -d cmd/kojo ] || { echo "cmd/kojo is missing: there is no binary to build yet" >&2; exit 1; }
arch="${ARCH:-$(docker version --format '{{.Server.Arch}}' 2>/dev/null || go env GOARCH)}"

ctx=dist/docker
rm -rf "$ctx"
mkdir -p "$ctx/linux/$arch"

pkg=github.com/xavidop/kojo/internal/version
commit="$(git rev-parse --short HEAD 2>/dev/null || echo none)"
date="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo "==> build kojo (linux/$arch)"
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build \
	-ldflags "-s -w -X $pkg.Version=dev -X $pkg.Commit=$commit -X $pkg.Date=$date" \
	-o "$ctx/linux/$arch/kojo" ./cmd/kojo

cp Dockerfile LICENSE NOTICE "$ctx/"
for f in THIRD_PARTY_NOTICES.md THIRD_PARTY_LICENSES.csv; do
	if [ -f "$f" ]; then cp "$f" "$ctx/"; fi
done

# buildx sets TARGETPLATFORM, which the Dockerfile's COPY needs, and --load puts
# the image in the local image store whichever builder is selected.
echo "==> docker buildx build $image"
docker buildx build --load --platform "linux/$arch" -t "$image" "$ctx"
echo "built $image (linux/$arch); try: docker run --rm $image version"
