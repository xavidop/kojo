# syntax=docker/dockerfile:1

# kind node image with gVisor: runsc, its containerd shim and the gvisor-bin/
# helpers in /usr/local/bin, and a containerd runtime handler named "runsc".
#
# Built by ../up.sh with the build args taken from ../versions.env. Kata is
# not here: kind nodes are containers, and Kata needs to start VMs.

ARG KIND_NODE_IMAGE

# The node image has curl and tar but no bzip2, so the download happens in a
# throwaway stage of the same image and only the binaries are copied over.
FROM ${KIND_NODE_IMAGE} AS gvisor
ARG TARGETARCH
ARG GVISOR_RELEASE
ARG GVISOR_SHA512_AARCH64
ARG GVISOR_SHA512_X86_64
RUN clean-install bzip2
RUN set -eu; \
    case "${TARGETARCH}" in \
      arm64) arch=aarch64; sum="${GVISOR_SHA512_AARCH64}" ;; \
      amd64) arch=x86_64; sum="${GVISOR_SHA512_X86_64}" ;; \
      *) echo "gVisor has no release for ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    url="https://storage.googleapis.com/gvisor/releases/release/${GVISOR_RELEASE}/${arch}/gvisor.tar.bz2"; \
    curl -fsSL -o /tmp/gvisor.tar.bz2 "${url}"; \
    echo "${sum}  /tmp/gvisor.tar.bz2" | sha512sum -c -; \
    mkdir -p /opt/gvisor; \
    tar -xjf /tmp/gvisor.tar.bz2 -C /opt/gvisor; \
    test -x /opt/gvisor/runsc; \
    test -x /opt/gvisor/containerd-shim-runsc-v1

FROM ${KIND_NODE_IMAGE}
# runsc looks for gvisor-bin/ next to its own binary, so all three stay
# together.
COPY --from=gvisor /opt/gvisor/ /usr/local/bin/
COPY runsc.toml /etc/containerd/runsc.toml
COPY containerd-runsc.toml /tmp/containerd-runsc.toml
RUN cat /tmp/containerd-runsc.toml >> /etc/containerd/config.toml \
 && rm /tmp/containerd-runsc.toml \
 && runsc --version
