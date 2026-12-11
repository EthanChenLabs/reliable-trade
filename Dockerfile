# syntax=docker/dockerfile:1
# 一个镜像包含 server / worker / migrate 三个二进制，由启动命令选择。

FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN for c in server worker migrate; do \
      go build -ldflags "-s -w -X main.version=${VERSION}" -o /out/$c ./cmd/$c || exit 1; \
    done

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ /app/
COPY configs/config.example.yaml /app/configs/config.yaml
ENV RT_CONFIG=/app/configs/config.yaml
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/app/server"]
