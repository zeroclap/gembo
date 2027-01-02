# syntax=docker/dockerfile:1

# ---- deps: download modules and pre-compile the heavy ccxt dependency ----
# This layer is only invalidated when go.mod/go.sum change, not on source edits.
# It runs on the builder's own platform and cross-compiles for the target, so an
# amd64 image built on an arm64 machine is not compiled under emulation.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS deps

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

# Set once here and inherited by every build stage. The compiled packages below
# are reused only by builds with the same target and the same -trimpath.
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH

# Pre-compile ccxt so it lands in the build cache before any source is copied.
# A throw-away main that imports the packages actually used by the exchange
# adapters is enough to trigger full compilation of the library.
RUN mkdir -p /tmp/warmup && cat > /tmp/warmup/main.go <<'EOF'
package main

import (
	_ "github.com/ccxt/ccxt/go/v4"
	_ "github.com/ccxt/ccxt/go/v4/pro"
)

func main() {}
EOF
RUN go build -v -trimpath -o /dev/null /tmp/warmup/main.go

# ---- build each binary in its own stage so they compile in parallel ----
FROM deps AS build-market-data-collector
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/market-data-collector ./cmd/market-data-collector

FROM deps AS build-account-data-collector
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/account-data-collector ./cmd/account-data-collector

FROM deps AS build-api
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api

# public-api (issue #393) serves the market data to anyone, on a host of its own.
FROM deps AS build-public-api
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/public-api ./cmd/public-api

# admin-api (issue #398) halts and resumes the platform, for staff alone.
FROM deps AS build-admin-api
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/admin-api ./cmd/admin-api

FROM deps AS build-arbitrage-worker
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/arbitrage-worker ./cmd/arbitrage-worker

FROM deps AS build-position-manager
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/position-manager ./cmd/position-manager

# notifier (issue #356) fills each user's inbox from the database.
FROM deps AS build-notifier
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/notifier ./cmd/notifier

# wallet-manager (issue #384) sends the moves of money users confirmed.
FROM deps AS build-wallet-manager
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/wallet-manager ./cmd/wallet-manager

# migrate (issue #76) applies the database migrations once per release.
FROM deps AS build-migrate
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/migrate ./cmd/migrate

# private-smoke (issue #72) is the read-only check of the CI test accounts.
FROM deps AS build-private-smoke
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/private-smoke ./cmd/private-smoke

# private-flatten (issue #74) closes whatever the CI test accounts hold, with
# nothing but their keys: the emergency command after a private run that failed.
FROM deps AS build-private-flatten
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/private-flatten ./cmd/private-flatten

# private-integration (issue #73) is each venue's private integration tests,
# compiled, and the command that runs them in turn on the CI test accounts.
FROM deps AS build-private-integration
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/private-integration ./cmd/private-integration && \
    for v in bybit binance okx aster hyperliquid whitebit; do \
      go test -c -tags private_integration -trimpath -ldflags="-s -w" -o /out/$v.test ./internal/exchanges/$v || exit 1; \
      # With no test files in the context, go test -c writes nothing and succeeds.
      test -x /out/$v.test || { echo "no tests were compiled for $v: see .dockerignore"; exit 1; }; \
    done

# private-reconnect-check (issue #68) cuts the connections of the CI test
# accounts' position streams and watches them come back, under the race detector.
# -race needs cgo, so unlike the others it does not start from deps: it is built
# with Debian's toolchain, for the platform of the image, and runs on glibc.
FROM golang:1.26-bookworm AS build-private-reconnect-check
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 go build -race -trimpath -o /out/private-reconnect-check ./cmd/private-reconnect-check

# e2e-private (issue #74) runs every service under the ci profile, with real
# orders on the CI test accounts. The replay collector is never built here either.
FROM deps AS build-e2e-private
ARG COMMIT=unknown
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api && \
    go build -trimpath -ldflags="-s -w" -o /out/admin-api ./cmd/admin-api && \
    go build -trimpath -ldflags="-s -w" -o /out/market-data-collector ./cmd/market-data-collector && \
    go build -trimpath -ldflags="-s -w" -o /out/account-data-collector ./cmd/account-data-collector && \
    go build -trimpath -ldflags="-s -w" -o /out/arbitrage-worker ./cmd/arbitrage-worker && \
    go build -trimpath -ldflags="-s -w" -o /out/position-manager ./cmd/position-manager && \
    go build -trimpath -ldflags="-s -w -X main.commit=${COMMIT}" -o /out/e2e-private ./cmd/e2e-private

# gembo, the operator CLI that the private e2e drives (issue #119), and
# gembo-admin, staff's, which it halts and resumes with (issue #401). They are a
# module of their own, outside this build context, so a build that needs this
# stage names it: --build-context cli=../cli (make docker-build-e2e-private does).
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build-gembo
WORKDIR /src
COPY --from=cli go.mod go.sum ./
RUN go mod download
COPY --from=cli cmd ./cmd
COPY --from=cli internal ./internal
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/gembo ./cmd/gembo && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/gembo-admin ./cmd/gembo-admin

# e2e-public (issue #7) runs the real collector and API with a throwaway Redis
# against the live exchange, so it needs those and its own binary. A run of several
# exchanges (-opportunities, issue #238) also starts the worker. The replay
# collector (build tag e2ereplay) is deliberately never built here: nothing in
# any image can serve recorded data.
FROM deps AS build-e2e-public
ARG COMMIT=unknown
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api && \
    go build -trimpath -ldflags="-s -w" -o /out/market-data-collector ./cmd/market-data-collector && \
    go build -trimpath -ldflags="-s -w" -o /out/arbitrage-worker ./cmd/arbitrage-worker && \
    go build -trimpath -ldflags="-s -w -X main.commit=${COMMIT}" -o /out/e2e-public ./cmd/e2e-public

# ---- runtime images ----
FROM gcr.io/distroless/static-debian12 AS market-data-collector
COPY --from=build-market-data-collector /out/market-data-collector /market-data-collector
COPY configs/config.yaml /configs/config.yaml
ENTRYPOINT ["/market-data-collector"]

FROM gcr.io/distroless/static-debian12 AS account-data-collector
COPY --from=build-account-data-collector /out/account-data-collector /account-data-collector
COPY configs/config.yaml /configs/config.yaml
ENTRYPOINT ["/account-data-collector"]

FROM gcr.io/distroless/static-debian12 AS api
COPY --from=build-api /out/api /api
COPY configs/config.yaml /configs/config.yaml
EXPOSE 8080
ENTRYPOINT ["/api"]

FROM gcr.io/distroless/static-debian12:nonroot AS public-api
COPY --from=build-public-api /out/public-api /public-api
COPY configs/config.yaml /configs/config.yaml
EXPOSE 8080
ENTRYPOINT ["/public-api"]

FROM gcr.io/distroless/static-debian12:nonroot AS admin-api
COPY --from=build-admin-api /out/admin-api /admin-api
COPY configs/config.yaml /configs/config.yaml
EXPOSE 8082
ENTRYPOINT ["/admin-api"]

FROM gcr.io/distroless/static-debian12 AS arbitrage-worker
COPY --from=build-arbitrage-worker /out/arbitrage-worker /arbitrage-worker
COPY configs/config.yaml /configs/config.yaml
ENTRYPOINT ["/arbitrage-worker"]

FROM gcr.io/distroless/static-debian12 AS position-manager
COPY --from=build-position-manager /out/position-manager /position-manager
COPY configs/config.yaml /configs/config.yaml
ENTRYPOINT ["/position-manager"]

FROM gcr.io/distroless/static-debian12 AS notifier
COPY --from=build-notifier /out/notifier /notifier
COPY configs/config.yaml /configs/config.yaml
ENTRYPOINT ["/notifier"]

FROM gcr.io/distroless/static-debian12 AS wallet-manager
COPY --from=build-wallet-manager /out/wallet-manager /wallet-manager
COPY configs/config.yaml /configs/config.yaml
ENTRYPOINT ["/wallet-manager"]

FROM gcr.io/distroless/static-debian12 AS migrate
COPY --from=build-migrate /out/migrate /migrate
COPY configs/config.yaml /configs/config.yaml
ENTRYPOINT ["/migrate"]

# Dumps the database into the backup bucket every day, and restores a dump
# (issue #76). pg_dump refuses a server with a newer major version than its own.
FROM alpine:3.25 AS backup
RUN apk add --no-cache postgresql17-client curl jq && adduser -D -u 10001 backup
COPY --chmod=0755 deployments/backup/backup.sh /usr/local/bin/gembo-backup
USER backup
ENTRYPOINT ["/usr/local/bin/gembo-backup"]
CMD ["daily"]

# Reads the CI test accounts (issue #72). Its keys arrive as environment
# variables when it runs; the image holds none, and no config file.
FROM gcr.io/distroless/static-debian12:nonroot AS private-smoke
COPY --from=build-private-smoke /out/private-smoke /private-smoke
ENTRYPOINT ["/private-smoke"]

# Cuts and watches the position streams of the CI test accounts (issue #68). It
# sends no order. Its keys arrive as environment variables when it runs; the image
# holds none, and no config file. The race detector writes its reports to a file,
# which the command reads and judges itself, so the detector's own exit code is 0.
FROM gcr.io/distroless/base-debian12:nonroot AS private-reconnect-check
COPY --from=build-private-reconnect-check /out/private-reconnect-check /private-reconnect-check
ENV GORACE="halt_on_error=0 exitcode=0 log_path=/tmp/private-reconnect-race"
ENTRYPOINT ["/private-reconnect-check"]

# Runs as the live e2e job on the non-US egress runner (issue #7). It starts
# its own throwaway Redis, so the image carries redis-server. No exchange or
# account credentials, no Postgres, no production access: public endpoints only.
FROM alpine:3.25 AS e2e-public
RUN apk add --no-cache redis ca-certificates && adduser -D -u 10001 e2e
COPY --from=build-e2e-public /out/ /usr/local/bin/
COPY configs/config.yaml /configs/config.yaml
USER e2e
ENTRYPOINT ["/usr/local/bin/e2e-public", "-mode", "live", "-bin-dir", "/usr/local/bin", "-config", "/configs/config.yaml"]

# Closes everything the CI test accounts hold (issue #74). Its keys arrive as
# environment variables when it runs; the image holds none, and no config file.
FROM gcr.io/distroless/static-debian12:nonroot AS private-flatten
COPY --from=build-private-flatten /out/private-flatten /private-flatten
ENTRYPOINT ["/private-flatten"]

# Makes every private call on the CI test accounts, with a real order on each
# (issue #73). Its keys arrive as environment variables when it runs; the image
# holds none. The config file is where the order guard's ci caps come from.
FROM gcr.io/distroless/static-debian12:nonroot AS private-integration
COPY --from=build-private-integration /out/ /usr/local/bin/
COPY configs/config.yaml /configs/config.yaml
ENV GEMBO_PRIVATE_CONFIG=/configs/config.yaml
ENTRYPOINT ["/usr/local/bin/private-integration"]

# The private e2e (issue #74). It starts its own throwaway Redis and Postgres, so
# the image carries both servers (neither runs as root, so neither does this).
# The test accounts' keys arrive as environment variables when it runs; the image
# holds none. The processes it starts never see them: the run stores them
# through the API, as an operator would.
FROM alpine:3.25 AS e2e-private
RUN apk add --no-cache redis postgresql17 ca-certificates && adduser -D -u 10001 e2e
COPY --from=build-e2e-private /out/ /usr/local/bin/
COPY --from=build-gembo /out/gembo /out/gembo-admin /usr/local/bin/
COPY configs/config.yaml /configs/config.yaml
USER e2e
WORKDIR /home/e2e
ENTRYPOINT ["/usr/local/bin/e2e-private", "-bin-dir", "/usr/local/bin", "-config", "/configs/config.yaml"]
