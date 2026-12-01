# Treno server image — one image, commands per role (PLAN_docker_clickhouse.md §1):
#   collector: npx tsx packages/collector/src/index.ts
#   api:       npx tsx packages/api/src/server.ts       (port 8787)
#   trainer:   node bin/train-loop.mjs                  (nightly 03:30 Rome loop)
#   collector (Go port, opt-in): treno-collector        (docs/go-collector.md)
#
# node:24 for built-in node:sqlite + zlib zstd; tsx runs TS directly, no build step.
#
# The default target is still the Node image (last stage) and the Node
# collector stays its CMD. The Go collector is a static binary built in its
# own stage; it is copied into the default image (/usr/local/bin) so a stack
# can switch by changing only the collector's command, and it is also
# published as the slim `collector-go` target:
#   docker build --target collector-go -t treno-collector-go .

# ---- Go collector: static binary (CGO SQLite), cross-compiled natively ----
FROM --platform=$BUILDPLATFORM golang:1.24-bookworm AS collector-go-build
ARG TARGETARCH
RUN if [ "$TARGETARCH" = "arm64" ] && [ "$(dpkg --print-architecture)" != "arm64" ]; then \
      apt-get update && apt-get install -y --no-install-recommends gcc-aarch64-linux-gnu libc6-dev-arm64-cross && rm -rf /var/lib/apt/lists/*; \
    fi
WORKDIR /src
COPY collector-go/go.mod collector-go/go.sum ./
RUN go mod download
COPY collector-go/cmd ./cmd
COPY collector-go/internal ./internal
RUN if [ "$TARGETARCH" = "arm64" ] && [ "$(dpkg --print-architecture)" != "arm64" ]; then export CC=aarch64-linux-gnu-gcc; fi; \
    CGO_ENABLED=1 GOOS=linux GOARCH=$TARGETARCH go build -trimpath \
      -tags 'netgo osusergo sqlite_omit_load_extension' \
      -ldflags '-s -w -extldflags "-static"' \
      -o /out/treno-collector ./cmd/treno-collector

# ---- slim Go-collector image (no Node): same env vars, /data layout, user ----
FROM gcr.io/distroless/static-debian12 AS collector-go
COPY --from=collector-go-build /out/treno-collector /usr/local/bin/treno-collector
ENV TRENO_DATA_DIR=/data
WORKDIR /data
VOLUME /data
ENTRYPOINT ["/usr/local/bin/treno-collector"]

# ---- default image (Node) ----
FROM node:24-slim
# System CA roots. node:24-slim ships none (Node uses its own bundled Mozilla
# roots, so the Node roles never noticed); the Go collector uses the OS store
# and crash-looped on the GTFS download without it (2026-12-01). The binary
# also embeds fallback roots now; this keeps the OS store current with image
# rebuilds. `treno-collector --selfcheck` verifies it in CI.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /app

# dependency layer: workspace manifests only, then full install (tsx/typescript are devDeps)
COPY package.json package-lock.json tsconfig.json ./
COPY packages/core/package.json packages/core/
COPY packages/gtfs/package.json packages/gtfs/
COPY packages/providers/package.json packages/providers/
COPY packages/storage/package.json packages/storage/
COPY packages/collector/package.json packages/collector/
COPY packages/api/package.json packages/api/
RUN npm ci --no-audit --no-fund

COPY packages ./packages
COPY bin ./bin
COPY apps/web ./apps/web
# opt-in Go collector (not the default CMD): command ["treno-collector"]
COPY --from=collector-go-build /out/treno-collector /usr/local/bin/treno-collector

ENV TRENO_DATA_DIR=/data
RUN mkdir -p /data
VOLUME /data
EXPOSE 8787

# slim has no curl/wget — probe the cheap liveness route with node's built-in fetch.
# (/api/health computes table counts; keep it for humans/monitors, not a 30 s probe.)
# (Roles that don't serve HTTP disable this in docker-compose.yml.)
HEALTHCHECK --interval=60s --timeout=5s --start-period=20s --retries=3 \
  CMD node -e "fetch('http://127.0.0.1:8787/api/healthz').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"

CMD ["npx", "tsx", "packages/collector/src/index.ts"]
