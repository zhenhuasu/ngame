# 多阶段构建：编译指定服务（通过 build arg SERVICE 指定）。
# 用法：docker build -f deploy/docker/Dockerfile --build-arg SERVICE=battle -t ngame/battle .
FROM golang:1.26 AS builder
WORKDIR /src
ENV CGO_ENABLED=0 GOOS=linux
COPY go.mod go.sum ./
COPY engine/go.mod ./engine/
RUN go mod download
COPY . .
ARG SERVICE
RUN go build -trimpath -o /out/app ./cmd/${SERVICE}

FROM gcr.io/distroless/static-debian12
COPY --from=builder /out/app /app
COPY --from=builder /src/configs /configs
ENTRYPOINT ["/app"]
