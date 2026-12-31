# qits-workspaces-goservice: one static Go binary and git, on UBI minimal.
#
# Build from the repository root:
#
#     docker build -f docker/Dockerfile --build-arg QITS_DOMAIN=<domain> \
#       --secret id=qits-client-id,src=<file> --secret id=qits-client-secret,src=<file> .
#
# MODULES COME THROUGH THE PLATFORM, never from proxy.golang.org: GOPROXY is the platform
# registry's hosted modules, then registry.qits's cache of proxy.golang.org, then off. The go-service
# recipe passes GOPROXY and GONOSUMDB as build args; without them both are derived from
# QITS_DOMAIN. Both hosts are gated: the RUN that downloads turns the two secrets into a netrc
# (login = id, password = secret). The modules lie in a cache mount all
# Go images share, never in a layer, and the same RUN builds, with GOPROXY=off.

ARG QITS_DOMAIN=wohlben.eu

# THE WORKSPACE IMAGE PIN (qits-3931). Not a build input: nothing below uses it. It is the
# qits/workspace version this service starts every workspace container from, read from this line by
# the code itself (docker/pin.go embeds this file), so the binary carries it.
#
# It sits HERE because this is a line qits-maintenance already moves: it reads ARG image defaults in
# docker/ Dockerfiles and its bump train rewrites them when the image releases, exactly as it moves
# qits-projects-goservice's PROJECT_AGENT_IMAGE (qits-3926). qits-workspace-daemon pushes
# qits/workspace, so its release bumps this line, the bump goes through this repository's release
# request, and the workspaces follow. It replaces the Go constant config.WorkspaceImageVersion, which
# no bump ever moved. Do not hand-edit it to chase a release. QITS_WORKSPACES_IMAGE_VERSION_OVERRIDE
# still replaces it, as an emergency override only.
#
# Keep it one ARG with one registry-qualified reference ending in qits/workspace:<version>: that is
# the shape both the bump train and docker/pin.go read.
ARG WORKSPACE_IMAGE=registry.qits.${QITS_DOMAIN}/qits/workspace:2026.1231.165001

# THE QITS CLI PIN (qits-6045): the image of its MCP service, which holds the static `qits`
# binary at /work/qits, used by WS /workspaces/agent/{agentId}/tui (`qits agents open --web`).
# qits-maintenance moves this pin automatically on every qits-platform-access-monorepo release.
ARG QITS_CLI_IMAGE=registry.qits.${QITS_DOMAIN}/qits/qits-platform-access-mcp-service:2026.1231.171403

FROM ${QITS_CLI_IMAGE} AS qits-cli

# --- build: the static binary -----------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://registry.qits.$QITS_DOMAIN/artifacts/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    [ "$status" = 0 ] || exit "$status"; \
    GOPROXY=off go build -trimpath -ldflags '-s -w' -o /out/qits-workspaces-goservice .

# --- runtime ------------------------------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/redhat/ubi9/ubi-minimal:9.6
WORKDIR /work

# git-core: branch merge, cleanup and the sweep run git against the service's own mirrors (qits-3347).
# curl-minimal is already there, for the deployer's health check.
RUN microdnf install -y --nodocs --setopt=install_weak_deps=0 git-core \
 && microdnf clean all \
 && git --version && curl --version >/dev/null

COPY --from=build --chown=1001:root /out/qits-workspaces-goservice /work/qits-workspaces-goservice
COPY --from=qits-cli --chown=1001:root --chmod=0755 /work/qits /usr/local/bin/qits
RUN scratch=$(mktemp -d) \
 && HOME="$scratch" TMPDIR="$scratch" /usr/local/bin/qits -V >/dev/null \
 && rm -rf "$scratch"

# The service's volumes: /data for the transcript store (qits-3345) and /git-cache for the
# internal git mirrors and worktrees cache (qits-3347, split in qits-6000). Writable by the
# service's user, as in the Java image.
RUN mkdir -p /data /git-cache && chown -R 1001:root /data /git-cache && chmod -R 775 /data /git-cache

ENV HOME=/tmp QITS_WORKSPACES_DATA_DIR=/data/workspaces QITS_WORKSPACES_GIT_CACHE_DIR=/git-cache
# 443: TLS of its own when the deployer hands over a certificate (`tls: wildcard`, qits-3260).
# uid 1001 binds it: Docker sets net.ipv4.ip_unprivileged_port_start=0 in a container.
EXPOSE 8080 443
USER 1001
ENTRYPOINT ["/work/qits-workspaces-goservice"]
