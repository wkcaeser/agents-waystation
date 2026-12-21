# syntax=docker/dockerfile:1
FROM node:22-alpine AS web
RUN corepack enable
WORKDIR /src
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY src/apps/client/package.json src/apps/client/package.json
COPY src/apps/shell-desktop/package.json src/apps/shell-desktop/package.json
COPY src/packages/protocol/package.json src/packages/protocol/package.json
COPY src/packages/client-core/package.json src/packages/client-core/package.json
RUN pnpm install --frozen-lockfile
COPY src/apps/client src/apps/client
COPY src/packages/protocol src/packages/protocol
COPY src/packages/client-core src/packages/client-core
# build.mjs imports the offline vendored-DSH integrity verifier.
COPY scripts/check-vendor-integrity.mjs scripts/check-vendor-integrity.mjs
RUN pnpm --filter @waystation/client build

FROM golang:1.27.3-alpine AS build
RUN apk add --no-cache git ca-certificates
WORKDIR /src
COPY go.work go.work.sum ./
COPY src/packages/protocol src/packages/protocol
COPY src/services/server src/services/server
COPY src/services/connector src/services/connector
RUN CGO_ENABLED=0 go build -trimpath -o /out/waystation-server ./src/services/server/cmd/waystation-server \
 && CGO_ENABLED=0 go build -trimpath -o /out/waystation-connector ./src/services/connector/cmd/waystation-connector

FROM alpine:3.22
# Runtime deps copied from the build stage so the runtime layer needs no apk
# network access (busybox provides wget for HEALTHCHECK).
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
RUN adduser -D -H -u 10001 waystation
WORKDIR /app
COPY --from=build /out/waystation-server /usr/local/bin/waystation-server
COPY --from=build /out/waystation-connector /usr/local/bin/waystation-connector
COPY --from=web /src/src/apps/client/dist /app/web
# The default local asset store must exist and be writable by the non-root
# runtime user. Compose mounts a named volume over this directory.
RUN mkdir -p /data/assets && chown -R waystation:waystation /app /data/assets
ENV WAYSTATION_ASSET_DIR=/data/assets \
    WAYSTATION_WEB_DIR=/app/web \
    WAYSTATION_HOST=0.0.0.0 \
    WAYSTATION_PORT=8080
USER waystation
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=3s --start-period=20s --retries=5 \
  CMD wget -qO- http://127.0.0.1:8080/readyz >/dev/null || exit 1
ENTRYPOINT ["waystation-server"]
