# syntax=docker/dockerfile:1

# Builder and runtime share the Debian release so glibc/libstdc++ match.
ARG GO_VERSION=1.27
ARG DEBIAN=trixie
ARG DISTROLESS=debian13
# The agent image (--target agent) only: Node for the Pi harness. Pi's
# version and its whole dependency tree are locked in agent/pi/.
ARG NODE_VERSION=24.24.0

FROM golang:${GO_VERSION}-${DEBIAN} AS build-core
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=unknown
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -tags duckdb_arrow \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
      -o /out/curral ./cmd/curral

FROM build-core AS build
# Extensions are installed at build time with the binary's own DuckDB, so the
# container boots offline and always gets the same extension builds.
ARG EXTENSIONS="httpfs avro iceberg"
RUN /out/curral install-extensions --extension-dir /out/extensions ${EXTENSIONS} \
 && mkdir -p /out/var/lib/curral/tmp /out/var/log/curral

# The agent image's binary: the same source with the chat agent compiled in
# (-tags agent). Only `--target agent` builds this stage; the default binary
# above has none of the agent's code. The extensions come from the build
# stage: both binaries embed the same DuckDB.
FROM build AS build-agent
ARG VERSION=dev
ARG COMMIT=unknown
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -tags "duckdb_arrow agent" \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
      -o /out/curral-agent ./cmd/curral

# Agent image: `docker build --target agent .` (published with the -agent tag
# suffix). curral built with the agent (build-agent) and the same DuckDB
# extensions as the default image, plus Node, the Pi coding-agent harness
# (locked) and the chart extension, for `curral serve --agent`. It is not
# distroless: Pi needs Node. The default image (the last stage, below)
# depends on neither this stage nor build-agent.
#
# Where things live:
#   pi                                    on PATH (/usr/local/bin/pi, a link
#                                         into /opt/curral/agent/pi)
#   /opt/curral/agent/extension/index.ts  the chart extension (config key
#                                         chart_extension; pi_bin: pi)
#   /var/lib/curral/agent                 writable, for session_dir
#   /home/node                            writable home of the node user
# The agent stays off until a config file is mounted and named with
# --agent or CURRAL_AGENT (for example /etc/curral/agent.yaml).
FROM node:${NODE_VERSION}-${DEBIAN}-slim AS agent
# CA certificates for curral's own HTTPS (Slack, Telegram, object storage)
# and tzdata, which the distroless base provides in the default image.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tzdata \
 && rm -rf /var/lib/apt/lists/*
ENV PI_SKIP_VERSION_CHECK=1
# Pi from agent/pi/package-lock.json: npm ci installs exactly the locked tree,
# checks every package's integrity hash, and fails if the lockfile and
# package.json disagree. No install scripts run (see agent/pi/README.md).
WORKDIR /opt/curral/agent/pi
COPY agent/pi/package.json agent/pi/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --omit=dev --ignore-scripts --no-audit --no-fund \
 && ln -s /opt/curral/agent/pi/node_modules/.bin/pi /usr/local/bin/pi \
 && pi --version
WORKDIR /opt/curral/agent/extension
COPY agent/extension/package.json agent/extension/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --omit=dev --ignore-scripts --no-audit --no-fund
COPY agent/extension/index.ts agent/extension/README.md ./
COPY agent/extension/src ./src
COPY agent/extension/fonts ./fonts
COPY --from=build-agent /out/curral-agent /usr/local/bin/curral
COPY --from=build --chown=node:node /out/extensions /opt/curral/extensions
COPY --from=build --chown=node:node /out/var/lib/curral /var/lib/curral
COPY --from=build --chown=node:node /out/var/log/curral /var/log/curral
RUN install -d -o node -g node /var/lib/curral/agent
USER node
WORKDIR /var/lib/curral
ENV HOME=/home/node \
    CURRAL_LISTEN=:8080 \
    CURRAL_EXTENSION_DIR=/opt/curral/extensions \
    CURRAL_TEMP_DIR=/var/lib/curral/tmp \
    CURRAL_LOG_FORMAT=json
EXPOSE 8080 9090
HEALTHCHECK --interval=15s --timeout=5s --start-period=30s CMD ["/usr/local/bin/curral", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/curral"]
CMD ["serve"]

# Gateway, worker and quota coordinator. Keep standalone-only settings
# out of this image because cluster commands reject unsupported variables.
FROM gcr.io/distroless/cc-${DISTROLESS}:nonroot AS cluster
COPY --from=build-core /out/curral /usr/local/bin/curral
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/curral"]

# Default image (`docker build .` builds this last stage).
FROM gcr.io/distroless/cc-${DISTROLESS}:nonroot
COPY --from=build /out/curral /usr/local/bin/curral
COPY --from=build --chown=nonroot:nonroot /out/extensions /opt/curral/extensions
COPY --from=build --chown=nonroot:nonroot /out/var/lib/curral /var/lib/curral
COPY --from=build --chown=nonroot:nonroot /out/var/log/curral /var/log/curral
WORKDIR /var/lib/curral
ENV CURRAL_LISTEN=:8080 \
    CURRAL_EXTENSION_DIR=/opt/curral/extensions \
    CURRAL_TEMP_DIR=/var/lib/curral/tmp \
    CURRAL_LOG_FORMAT=json
EXPOSE 8080 9090
HEALTHCHECK --interval=15s --timeout=5s --start-period=30s CMD ["/usr/local/bin/curral", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/curral"]
CMD ["serve"]
