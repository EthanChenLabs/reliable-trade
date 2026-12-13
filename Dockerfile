# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# 同一镜像包含 server / worker / migrate / reconcile / demo / tenant-router，由启动命令选择。

FROM golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN set -- ./cmd/server ./cmd/worker ./cmd/migrate ./cmd/reconcile ./cmd/demo ./cmd/tenant-router; \
    go mod verify && go build -mod=readonly -buildvcs=false \
    -ldflags "-s -w -X main.version=${VERSION}" -o /out/ "$@" && \
    sh scripts/collect-image-licenses.sh /licenses "$@"

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG VERSION=dev
LABEL org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/ /app/
COPY --from=build /licenses/ /app/licenses/
COPY configs/config.example.yaml /app/configs/config.yaml
ENV RT_CONFIG=/app/configs/config.yaml
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/app/server"]
