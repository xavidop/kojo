# ghcr.io/xavidop/kojo: the kōjō binary on distroless, for linux/amd64 and
# linux/arm64. One image runs both workloads: `kojo serve` (the default
# command) and `kojo proxy` (the standalone egress proxy).
#
# GoReleaser (dockers_v2) builds it from a context that holds each platform's
# binary at <os>/<arch>/kojo plus the extra files; scripts/docker-build.sh
# (make docker) lays out the same context for one platform. The base has no
# shell or package manager and this file runs no command, so a cross-platform
# build needs no emulation. Dependabot keeps the base image's digest current.
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/kojo /usr/local/bin/kojo
# LICENSE and NOTICE always, and the THIRD_PARTY_* notices when the context has them.
COPY LICENSE NOTICE THIRD_PARTY_* /usr/share/doc/kojo/
# 8080: dashboard, API, webhooks, MCP, /healthz and /readyz.
# 9090: /metrics (server.metrics_listen; set it to :9090 in a container, its
#       default 127.0.0.1:9090 is not reachable from outside one).
# 3128: the egress proxy (embedded in `kojo serve`, or `kojo proxy`).
# 3129: the admin API of `kojo proxy`.
EXPOSE 8080 9090 3128 3129
# distroless's nonroot user, by number so Kubernetes' runAsNonRoot can verify it.
USER 65532:65532
# kōjō's state directory. WORKDIR after USER creates it owned by that user, so
# a volume mounted here is writable without a chown. The Helm chart mounts an
# emptyDir on it; the compose install a named volume.
WORKDIR /var/lib/kojo
ENTRYPOINT ["kojo"]
CMD ["serve", "-f", "/etc/kojo/kojo.yaml"]
