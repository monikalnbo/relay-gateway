# 多阶段构建：Go 编译 -> 小镜像运行。骨架阶段可构建，业务未实现。
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /relay ./cmd/relay

FROM alpine:3.20
RUN adduser -D -u 10001 relay
WORKDIR /app
COPY --from=build /relay /app/relay
COPY web /app/web
USER relay
EXPOSE 8080
ENTRYPOINT ["/app/relay"]
