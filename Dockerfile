# 多阶段构建：Go 编译 -> 小镜像运行。
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /relay ./cmd/relay

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 relay
WORKDIR /app
COPY --from=build /relay /app/relay
COPY scripts /app/scripts
COPY web /app/web
RUN mkdir -p /var/lib/relay-gateway/queue && chown -R relay:relay /var/lib/relay-gateway /app
USER relay
EXPOSE 8080
ENTRYPOINT ["/app/relay", "-config", "/app/config.yaml", "-scripts", "/app/scripts/redis"]
