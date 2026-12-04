// main 启动单进程流媒体服务，并在收到系统退出信号时关闭监听端口。
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"

	"github.com/zhoukunpeng504/1078_video_streamer_go/internal/server"
)

// main 从环境变量读取配置，随后同时运行 TCP 收流和 HTTP-FLV 服务。
func main() {
	cfg, err := server.ConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := server.New(cfg).Serve(ctx); err != nil {
		log.Fatal(err)
	}
}
