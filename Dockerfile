# syntax=docker/dockerfile:1
#
# artex-mcp: a static, CGO-free binary on distroless/static, run as UID 65532
# with no shell. Built by `make image`:
#
#   docker build -t artex-mcp:local .
#
# The container needs no writable root filesystem: the turn log lives in
# /data (a volume, owner-only), configuration is mounted read-only at
# /config, and secrets come from the environment.

ARG GO_VERSION=1.27
ARG BASE_IMAGE=gcr.io/distroless/static-debian12:nonroot

FROM golang:${GO_VERSION} AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN go build -buildvcs=false -ldflags="-s -w -X main.version=${VERSION}" -o /out/artex-mcp ./cmd/artex-mcp \
 && mkdir -p /out/root/data \
 && chmod 0700 /out/root/data

FROM ${BASE_IMAGE} AS artex-mcp
# /data is created owner-only for UID 65532, so a named volume mounted there
# starts out with the mode the turn log requires (0700).
COPY --from=build --chown=65532:65532 /out/root/ /
COPY --from=build /out/artex-mcp /artex-mcp
USER 65532:65532
# 8790: the model port, for ARTEX only (never publish it).
# 8795: the MCP port, for agents.
EXPOSE 8790 8795
ENTRYPOINT ["/artex-mcp"]
CMD ["serve", "--config", "/config/config.yaml"]
