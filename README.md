# JT/T 1078 流媒体服务器（Go）

接收 JT/T 1078 TCP 音视频包，将 H.264 或 H.265 视频转封装为 HTTP-FLV。服务直接解析 NALU、生成 FLV Tag，并在内存中保留最近一个 GOP；运行时不依赖 FFmpeg、PyAV、Redis 或 CGO。当前只输出视频，音频包会被忽略。

本项目的协议字段、端口、播放路径和取流请求参考 [Python 原版](https://github.com/zhoukunpeng504/1078_video_streamer/blob/main/1078_streamer_video.py)；FLV Tag 的写入方式参考 [DUALSTREAM-HTTPFLV](https://github.com/zhoukunpeng504/DUALSTREAM-HTTPFLV)。主码流和子码流是独立播放地址，不会在两路之间自动切换。

## 运行

```bash
go run .
```

服务监听：

| 用途 | 默认地址 |
| --- | --- |
| 主码流 TCP 收流 | `:22222` |
| 子码流 TCP 收流 | `:22219` |
| HTTP-FLV 播放 | `:22221` |

播放 URL：`http://服务器:22221/live/手机号_通道号_码流类型.live.flv`。码流类型 `0` 为主码流，`1` 为子码流。例如 `http://127.0.0.1:22221/live/13912345678_1_0.live.flv`。设备需按对应码流端口推送 JT/T 1078 TCP 数据。播放器需要支持 HTTP-FLV；H.265 使用 Enhanced FLV 的 `hvc1` 标识，播放器还需支持该扩展和 H.265 解码。

播放器请求时，服务会等待最多 15 秒，直到收到完整参数集和关键帧；未就绪返回 HTTP 503。已有流的观众从内存中最近的关键帧起播。连接 15 秒无视频会关闭。设备端 5 秒无数据会断开。单帧上限 8 MiB，每路 GOP 缓冲最多 256 帧或 16 MiB。慢速观众的缓存满后会被断开，不影响其他观众。

如需按需取流，设置 `JT1078_INVITE_URL` 为 JT/T 808 平台的 9101 取流 HTTP 接口。服务在该路码流未连接时，向接口 POST 原版格式的 JSON：

```json
{"clientId":"13912345678","channelNo":1,"ip":"192.0.2.10"}
```

`ip` 仅在设置 `JT1078_STREAM_IP` 时发送。JT/T 808 平台负责设备注册、信令和让设备连接本服务的正确收流端口；本项目不提供 JT/T 808 服务。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `JT1078_MAIN_ADDR` | `:22222` | 主码流监听地址 |
| `JT1078_SUB_ADDR` | `:22219` | 子码流监听地址 |
| `JT1078_HTTP_ADDR` | `:22221` | HTTP-FLV 监听地址 |
| `JT1078_INVITE_URL` | 空 | 9101 取流接口；为空时不主动取流 |
| `JT1078_STREAM_IP` | 空 | 取流请求中的 `ip` 字段 |
| `JT1078_INVITE_RETRIES` | `3` | 取流重试次数；`0` 关闭主动取流 |

## Docker

```bash
docker build -t 1078-video-streamer .
docker run --rm -p 22222:22222 -p 22219:22219 -p 22221:22221 \
  -e JT1078_INVITE_URL=http://jt808.example.com:8100/jt808/device/9101 \
  -e JT1078_STREAM_IP=192.0.2.10 \
  1078-video-streamer
```

`JT1078_STREAM_IP` 应填写设备可以连接到的宿主机地址。GitHub Actions 对 push、tag 和手动触发构建 `linux/amd64` 与 `linux/arm64` 镜像，并在非 PR 事件发布至 `ghcr.io/zhoukunpeng504/1078_video_streamer_go`。仓库需允许 Actions 写入 Packages。

## 开发

```bash
go test ./...
go vet ./...
```

代码入口在 `main.go`。每个设备 TCP 连接由 goroutine 收包并重组视频帧；每路码流用带锁的内存结构保存参数集、最近一个 GOP 和观众 channel。视频帧只封装一次 FLV Tag，同一份不可变字节数据发送给多个观众；每个 HTTP 连接由独立 goroutine 写出。`internal/jt1078` 解析 TCP 包，`internal/flv` 生成 AVC/HEVC FLV Tag，`internal/server` 负责连接、GOP 缓冲、按需取流及分发。整个服务只有一个 Go 进程，不使用 Redis 或子进程。
