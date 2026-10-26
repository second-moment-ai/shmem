# syntax=docker/dockerfile:1
#
# Container image for the shmem team memory server (shmem-mcp).
#
# The image is built from a published release tarball rather than from source,
# so it can be built by anyone with release access and no source checkout.
#
#   docker buildx build \
#     --platform linux/amd64,linux/arm64 \
#     --build-arg SHMEM_VERSION=0.3.18 \
#     -t registry.example.com/shmem-mcp:0.3.18 \
#     --push examples/kubernetes
#
# The result is a `scratch` image: the binaries, a CA bundle, and nothing
# else — no shell, no package manager, no base distribution. Both binaries
# are built CGO_ENABLED=0 with a pure-Go SQLite driver, so there is no libc
# to link against and nothing in the image to patch.
#
# Size is about 115 MB, essentially all of it the two Go binaries. Setting
# INCLUDE_CLI=false drops the `shmem` CLI and brings it to ~56 MB, at the
# cost of being unable to run `shmem admin status` inside the pod — which is
# the only introspection available, since there is no shell to exec into.

ARG SHMEM_VERSION=0.3.18
ARG INCLUDE_CLI=true

# ---- fetch: download, verify, extract -------------------------------------
FROM alpine:3.22 AS fetch

ARG SHMEM_VERSION
ARG INCLUDE_CLI
# Set automatically by buildx; matches the release asset naming exactly.
ARG TARGETARCH

RUN apk add --no-cache ca-certificates curl

WORKDIR /src
RUN set -eux; \
    f="shmem_${SHMEM_VERSION}_linux_${TARGETARCH}.tar.gz"; \
    base="https://github.com/second-moment-ai/homebrew-tap/releases/download/v${SHMEM_VERSION}"; \
    curl -fsSL -O "${base}/${f}"; \
    curl -fsSL -O "${base}/checksums.txt"; \
    # Fail the build on a checksum mismatch, and on an empty grep (a version
    # that does not exist returns a 404 page, not an asset).
    grep " ${f}\$" checksums.txt > want.txt; \
    test -s want.txt; \
    sha256sum -c want.txt; \
    mkdir -p /out/bin; \
    tar -xzf "${f}" -C /out/bin shmem shmem-mcp; \
    chmod 0755 /out/bin/shmem /out/bin/shmem-mcp; \
    if [ "${INCLUDE_CLI}" != "true" ]; then rm -f /out/bin/shmem; fi

# Directories the final image needs. `scratch` has no shell, so they cannot be
# created there — they are staged here and copied with ownership intact.
#
# /data is the fallback for a plain `docker run` with no volume; under
# Kubernetes the PersistentVolume is mounted over it.
# /tmp exists so the container still works with a read-only root filesystem
# (SQLite spills large sorts to a temp file).
RUN set -eux; \
    mkdir -p /out/data /out/tmp; \
    chown 65532:65532 /out/data /out/tmp; \
    chmod 1777 /out/tmp

# ---- runtime --------------------------------------------------------------
FROM scratch

ARG SHMEM_VERSION

LABEL org.opencontainers.image.title="shmem-mcp" \
      org.opencontainers.image.description="shmem team memory server" \
      org.opencontainers.image.version="${SHMEM_VERSION}" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.documentation="https://shmem.secondmoment.ai/docs/"

COPY --from=fetch /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=fetch /out/bin/ /usr/local/bin/
COPY --from=fetch --chown=65532:65532 /out/data /data
COPY --from=fetch --chown=65532:65532 /out/tmp /tmp

# SHMEM_ROOT is what the server actually reads; HOME is set because a few
# paths still resolve through the user home directory, and `scratch` has no
# /etc/passwd for os.UserHomeDir() to fall back to.
ENV SHMEM_ROOT=/data \
    HOME=/data

# Nonroot, matching the chart's securityContext. Numeric because there is no
# passwd database to resolve a name against.
USER 65532:65532

EXPOSE 8705

ENTRYPOINT ["/usr/local/bin/shmem-mcp"]

# --host 0.0.0.0 is required: shmem-mcp binds 127.0.0.1 by default, which in a
# container means nothing outside the network namespace can ever reach it and
# readiness probes never pass.
CMD ["--transport", "streamable-http", "--host", "0.0.0.0", "--port", "8705"]
