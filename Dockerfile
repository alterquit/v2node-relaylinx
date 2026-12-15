# Build go
FROM golang:1.27.5-alpine AS builder
WORKDIR /app
ENV CGO_ENABLED=0 GOEXPERIMENT=jsonv2
# Dependencies first so they are cached between source changes.
COPY go.mod go.sum ./
COPY third_party ./third_party
RUN go mod download
COPY . .
ARG VERSION=docker
RUN go build -trimpath -o v2node \
    -ldflags "-X 'github.com/wyx2685/v2node/cmd.version=${VERSION}' -s -w -buildid="

# Release
FROM alpine:3.23
# 安装必要的工具包
RUN apk --update --no-cache add tzdata ca-certificates \
    && cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime \
    && mkdir -p /etc/v2node/
COPY --from=builder /app/v2node /usr/local/bin

ENTRYPOINT [ "v2node", "server", "--config", "/etc/v2node/config.json"]
