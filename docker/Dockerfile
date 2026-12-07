# qits-workspaces-goservice: one static Go binary and git, on UBI minimal.
#
# Build from the repository root:
#
#     docker build -f docker/Dockerfile --build-arg QITS_DOMAIN=<domain> \
#       --secret id=qits-client-id,src=<file> --secret id=qits-client-secret,src=<file> .
#
# MODULES COME THROUGH THE PLATFORM, never from proxy.golang.org: GOPROXY is the platform
# registry's hosted modules, then qits-mirror's cache of proxy.golang.org, then off. The go-service
# recipe passes GOPROXY and GONOSUMDB as build args; without them both are derived from
# QITS_DOMAIN. Both hosts are gated: the RUN that downloads turns the two secrets into a netrc
# (login = id, password = secret). go.mod and go.sum are copied first, so the download is a cached
# layer until they change, and the build runs with GOPROXY=off.

ARG QITS_DOMAIN=wohlben.eu

# --- build: the static binary -----------------------------------------------------------------
FROM mirror.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://mirror.qits.$QITS_DOMAIN/mirror/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\nmachine mirror.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    exit "$status"
COPY . .
RUN GOPROXY=off go build -trimpath -ldflags '-s -w' -o /out/qits-workspaces-goservice .

# --- runtime ------------------------------------------------------------------------------------
FROM mirror.qits.${QITS_DOMAIN}/redhat/ubi9/ubi-minimal:9.6
WORKDIR /work

# git-core: branch merge, cleanup and the sweep run git against the service's own mirrors (qits-3347).
# curl-minimal is already there, for the deployer's health check.
RUN microdnf install -y --nodocs --setopt=install_weak_deps=0 git-core \
 && microdnf clean all \
 && git --version && curl --version >/dev/null

# The mirrors and their worktrees: a cache, refilled from the git host, so no volume. The process
# owns the directory.
RUN mkdir -p /data/workspaces && chown -R 1001:root /data && chmod -R 0770 /data
ENV QITS_WORKSPACES_DATA_DIR=/data/workspaces

COPY --from=build --chown=1001:root /out/qits-workspaces-goservice /work/qits-workspaces-goservice

# The transcript store's volume (qits-3345): writable by the service's user, as in the Java image.
RUN mkdir -p /data && chown -R 1001:root /data && chmod -R 775 /data

ENV HOME=/tmp QITS_WORKSPACES_DATA_DIR=/data/workspaces
EXPOSE 8080
USER 1001
ENTRYPOINT ["/work/qits-workspaces-goservice"]
