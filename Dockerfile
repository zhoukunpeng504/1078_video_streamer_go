FROM --platform=$BUILDPLATFORM golang:1.26-alpine3.23 AS builder
WORKDIR /src
COPY go.mod ./
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags='-s -w' -o /out/1078-video-streamer .

FROM alpine:3.23
RUN addgroup -S app && adduser -S -G app app
COPY --from=builder /out/1078-video-streamer /usr/local/bin/1078-video-streamer
USER app
EXPOSE 22219 22221 22222
# 22222端口 用于接收主码流
# 22219端口 用于接收子码流/辅助码流
# 22221端口 用于生成HTTPFLV视频流
# JT1078_INVITE_RETRIES   取流接口重试几次
ENTRYPOINT ["/usr/local/bin/1078-video-streamer"]
