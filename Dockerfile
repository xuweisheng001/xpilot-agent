# ---- build ----
FROM golang:1.26-alpine AS build
WORKDIR /src

# 构建期依赖代理。默认官方代理；网络受限环境用 --build-arg GOPROXY=https://goproxy.cn,direct 覆盖
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}

# 先拷依赖清单，利用层缓存：只改代码时不用重新下载依赖
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# modernc.org/sqlite 是纯 Go 实现，所以可以 CGO_ENABLED=0 产出静态二进制
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/worker  ./cmd/worker \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/api     ./cmd/api \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/migrate ./cmd/migrate

# ---- runtime ----
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -u 10001 app \
 && mkdir -p /data && chown app:app /data

WORKDIR /app
COPY --from=build /out/worker /out/api /out/migrate /app/
USER app

# SQLite 落在 /data（compose 里挂 volume）
ENV DB_PATH=/data/xtool.db
EXPOSE 8080

# 默认启动 worker；api 用 command 覆盖为 /app/api
CMD ["/app/worker"]
