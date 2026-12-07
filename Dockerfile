# ctmgr runtime image: Alpine + the pre-built ctmgr binary.
#
# The binary is NOT compiled inside Docker — the release workflow stages
# GoReleaser's per-arch binaries into the build context (docker/), and the
# CI docker job cross-compiles and stages them the same way. TARGETARCH
# (set by buildx) selects the matching one, so this single Dockerfile
# serves both the linux/amd64 + linux/arm64 release push and the
# single-arch build-only CI job.
#
# openssh-client provides ssh-keygen for `ctmgr ssh-keygen`; ca-certificates
# let outbound TLS work (GitHub API for future self-update). There is no
# docker CLI here on purpose: ctmgr drives the REMOTE host's docker over SSH.
FROM alpine:3.25

ARG TARGETOS
ARG TARGETARCH

RUN apk add --no-cache ca-certificates openssh-client

COPY ctmgr-${TARGETOS}-${TARGETARCH} /usr/local/bin/ctmgr
RUN chmod 0755 /usr/local/bin/ctmgr

ENTRYPOINT ["/usr/local/bin/ctmgr"]
