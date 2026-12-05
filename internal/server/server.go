// Package server 管理设备 TCP 收流、进程内 GOP 缓存和 HTTP-FLV 观众分发。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zhoukunpeng504/1078_video_streamer_go/internal/flv"
	"github.com/zhoukunpeng504/1078_video_streamer_go/internal/jt1078"
)

// Key 用手机号、通道号和主/子码流类型唯一标识一路视频。
type Key struct {
	Phone      string
	Channel    byte
	StreamType byte // 0 为主码流，1 为子码流。
}

// Frame 保存已经封装好的 FLV Tag；多个观众只共享读取这些字节。
type Frame struct {
	Sequence []byte // 当前 GOP 对应的解码器序列头。
	Video    []byte // 当前视频帧的 FLV Tag，发布后不再修改。
	Key      bool
	Version  uint64 // 编码或参数集变化时递增，提示观众重发序列头。
}

// stream 是一路码流的共享状态；所有字段都由 mu 保护。
// 设备连接写入，观众连接通过各自的有界 channel 读取。
type stream struct {
	mu       sync.Mutex
	owner    uint64 // 当前推流连接编号，防止旧连接断开时清理新连接。
	codec    flv.Codec
	params   flv.Parameters
	version  uint64
	baseTime uint64 // 本次推流首个可播放关键帧的设备时间戳。
	started  bool
	sequence []byte
	gop      []Frame // 从最近关键帧开始的可起播帧。
	gopBytes int
	subs     map[chan Frame]struct{}
	lastUsed time.Time
}

// newStream 创建一路空码流，先建立观众队列，再等待设备推流。
func newStream() *stream {
	// make 常用来初始化 slice map  chan， 这里创建一个{Frame: struct}的map
	// 然后用这个map初始化了stream，最后返回了一个指针
	return &stream{subs: make(map[chan Frame]struct{}),
		lastUsed: time.Now()}
}

// stream结构体的publish方法
// publish 更新参数集和 GOP，再把同一份 FLV Tag 分发到所有观众队列。
// 慢观众的队列满时只关闭该观众，不阻塞设备收流和其他观众。
func (s *stream) publish(owner uint64, input *jt1078.Frame) {
	codec := flv.Codec(input.Codec)
	nalus, err := flv.SplitNALUs(input.Data)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastUsed = time.Now()
	if s.owner != owner || s.codec != codec {
		// 新设备连接或编码切换后，旧 GOP 与参数集不能继续使用。
		if s.owner != 0 && s.owner != owner {
			s.closeSubscribers()
		}
		s.owner, s.codec = owner, codec
		s.params = flv.Parameters{}
		s.baseTime, s.started, s.sequence = 0, false, nil
		s.gop, s.gopBytes = nil, 0
		s.version++
	}
	if s.params.Update(codec, nalus) {
		// 参数集变化时等待下一关键帧，避免新旧解码配置混用。
		s.version++
		s.sequence = nil
		s.gop, s.gopBytes = nil, 0
	}
	if !s.params.Ready(codec) {
		return
	}
	key := flv.IsKey(codec, nalus)
	video := false
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		if codec == flv.H264 && n[0]&31 >= 1 && n[0]&31 <= 5 {
			video = true
		}
		if codec == flv.H265 && len(n) > 1 && (n[0]>>1)&63 <= 31 {
			video = true
		}
	}
	if !video {
		return
	}
	if key {
		s.gop, s.gopBytes = nil, 0
	}
	if !key && len(s.gop) == 0 {
		// 缺少关键帧时，P/B 帧无法作为新观众的起播点。
		return
	}
	if !s.started {
		s.baseTime, s.started = input.Timestamp, true
	}
	// FLV 时间戳从本次推流首个可播放关键帧起算，单位仍为毫秒。
	var timestamp uint32
	if input.Timestamp >= s.baseTime {
		timestamp = uint32(input.Timestamp - s.baseTime)
	}
	if key {
		// 每个新 GOP 保存自己的序列头，让随后接入的观众立即起播。
		sequence, err := flv.SequenceTag(codec, s.params, timestamp)
		if err != nil {
			return
		}
		s.sequence = sequence
	}
	f := Frame{Sequence: s.sequence, Video: flv.VideoTag(codec, timestamp, key, nalus), Key: key, Version: s.version}
	s.gop = append(s.gop, f)
	s.gopBytes += len(f.Video)
	if len(s.gop) > 256 || s.gopBytes > 16*1024*1024 {
		// 缓存超过帧数或字节上限时释放，等待下一关键帧重建 GOP。
		s.gop, s.gopBytes = nil, 0
	}
	for ch := range s.subs {
		select {
		case ch <- f:
		default:
			close(ch)
			delete(s.subs, ch)
		}
	}
}

// subscribe 在同一把锁下取得 GOP 快照并注册观众，避免快照与直播帧之间出现空档。
func (s *stream) subscribe() ([]Frame, chan Frame, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastUsed = time.Now()
	ch := make(chan Frame, 128)
	s.subs[ch] = struct{}{}
	return append([]Frame(nil), s.gop...), ch, s.owner != 0
}

// unsubscribe 移除观众；channel 的关闭也在 mu 下完成，避免与 publish 并发发送。
func (s *stream) unsubscribe(ch chan Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastUsed = time.Now()
	if _, ok := s.subs[ch]; ok {
		delete(s.subs, ch)
		close(ch)
	}
}

// release 仅清理当前连接拥有的流，旧连接不会误关闭后接入的设备流。
func (s *stream) release(owner uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastUsed = time.Now()
	if s.owner == owner {
		s.owner = 0
		s.sequence = nil
		s.started = false
		s.gop, s.gopBytes = nil, 0
		s.version++
		s.closeSubscribers()
	}
}

// closeSubscribers 关闭一路流的所有观众；调用方必须持有 s.mu。
func (s *stream) closeSubscribers() {
	for ch := range s.subs {
		close(ch)
		delete(s.subs, ch)
	}
}

// Config 保存监听地址以及向 JT/T 808 平台发起 9101 取流请求的配置。
type Config struct {
	MainAddr      string // 主码流 TCP 监听地址。
	SubAddr       string // 子码流 TCP 监听地址。
	HTTPAddr      string // HTTP-FLV 监听地址。
	InviteURL     string // JT/T 808 平台的 9101 取流接口。
	StreamIP      string // 请求体中的设备可访问收流 IP。
	InviteRetries int    // 单路流的最大取流次数。
}

// ConfigFromEnv 读取环境变量，并检查重试次数是否有效。
func ConfigFromEnv() (Config, error) {
	c := Config{
		MainAddr:      env("JT1078_MAIN_ADDR", ":22222"),
		SubAddr:       env("JT1078_SUB_ADDR", ":22219"),
		HTTPAddr:      env("JT1078_HTTP_ADDR", ":22221"),
		InviteURL:     os.Getenv("JT1078_INVITE_URL"),
		StreamIP:      os.Getenv("JT1078_STREAM_IP"),
		InviteRetries: 3, // 默认重试3次
	}
	if v := os.Getenv("JT1078_INVITE_RETRIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return c, errors.New("JT1078_INVITE_RETRIES must be a nonnegative integer")
		}
		c.InviteRetries = n
	}
	return c, nil
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// Server 是单个 Go 进程内的码流注册表和取流任务管理器。
type Server struct {
	cfg        Config
	mu         sync.Mutex // 保护 streams 和 inviting 两张表。
	streams    map[Key]*stream
	inviting   map[Key]bool  // 同一路流只允许一个取流重试协程。
	nextOwner  atomic.Uint64 // 为每个设备连接分配唯一编号。
	httpClient *http.Client  // 取流请求使用 4 秒超时。
}

// New 创建服务实例；视频帧只保存在本进程内存中。
func New(cfg Config) *Server {
	return &Server{cfg: cfg,
		streams:    make(map[Key]*stream),
		inviting:   make(map[Key]bool),
		httpClient: &http.Client{Timeout: 4 * time.Second}}
}

// get 查找或创建码流；持有注册表锁时更新最后使用时间。
func (s *Server) get(key Key) *stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.streams[key]
	if st == nil {
		st = newStream()
		s.streams[key] = st
	}
	st.mu.Lock()
	st.lastUsed = time.Now()
	st.mu.Unlock()
	return st
}

// pruneIdle 删除五分钟内没有设备和观众的码流，避免注册表无限增长。
func (s *Server) pruneIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, st := range s.streams {
		st.mu.Lock()
		idle := st.owner == 0 && len(st.subs) == 0 && time.Since(st.lastUsed) > 5*time.Minute
		st.mu.Unlock()
		if idle {
			delete(s.streams, key)
		}
	}
}

// Serve 同时启动主码流、子码流 TCP 入口和 HTTP-FLV 入口。
// 每个设备连接与 HTTP 观众由独立 goroutine 处理。
func (s *Server) Serve(ctx context.Context) error {
	main, err := net.Listen("tcp", s.cfg.MainAddr)
	// 启动主码流TCP server
	if err != nil {
		return fmt.Errorf("main listener: %w", err)
	} else {
		fmt.Println("main stream listen on", s.cfg.MainAddr)
	}
	sub, err := net.Listen("tcp", s.cfg.SubAddr)
	if err != nil {
		main.Close()
		return fmt.Errorf("sub listener: %w", err)
	} else {
		fmt.Println("sub stream listen on", s.cfg.SubAddr)
	}
	httpServer := &http.Server{Addr: s.cfg.HTTPAddr,
		Handler:           s,
		ReadHeaderTimeout: 8 * time.Second}
	go func() { <-ctx.Done(); main.Close(); sub.Close(); _ = httpServer.Shutdown(context.Background()) }()
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.pruneIdle()
			case <-ctx.Done():
				return
			}
		}
	}()
	errCh := make(chan error, 3)
	go func() { errCh <- s.accept(main, 0) }()
	go func() { errCh <- s.accept(sub, 1) }()
	go func() { errCh <- httpServer.ListenAndServe() }()
	log.Printf("JT1078 main=%s sub=%s HTTP-FLV=%s", s.cfg.MainAddr, s.cfg.SubAddr, s.cfg.HTTPAddr)
	err = <-errCh
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// accept 为每个设备 TCP 连接启动一个接收 goroutine。
func (s *Server) accept(listener net.Listener, streamType byte) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go s.receive(conn, streamType)
	}
}

// receive 在一个连接内按包读取、重组帧，再发布到对应的内存码流。
func (s *Server) receive(conn net.Conn, streamType byte) {
	defer conn.Close()
	owner := s.nextOwner.Add(1)
	owned := make(map[Key]*stream)
	defer func() {
		for _, st := range owned {
			st.release(owner)
		}
	}()
	reader := jt1078.NewReader(conn)
	var assembler jt1078.Assembler
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		packet, err := reader.Read()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("JT1078 read %s: %v", conn.RemoteAddr(), err)
			}
			return
		}
		frame, err := assembler.Push(packet)
		if err != nil {
			log.Printf("JT1078 assemble %s: %v", conn.RemoteAddr(), err)
			continue
		}
		if frame == nil {
			continue
		}
		key := Key{frame.Phone, frame.Channel, streamType}
		st := s.get(key)
		owned[key] = st
		st.publish(owner, frame)
	}
}

// livePath 保持 Python 版的播放地址格式：手机号_通道号_码流类型。
var livePath = regexp.MustCompile(`^/live/([0-9]+)_([0-9]+)_([01])\.live\.flv$`)

// ServeHTTP 先等待可独立解码的关键帧，再持续向观众写入 FLV Tag。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m := livePath.FindStringSubmatch(r.URL.Path)
	if r.Method != http.MethodGet || m == nil {
		http.NotFound(w, r)
		return
	}
	channel, err := strconv.ParseUint(m[2], 10, 8)
	if err != nil {
		http.Error(w, "invalid channel", http.StatusBadRequest)
		return
	}
	phone := m[1]
	//aa := '2' - '1'
	key := Key{phone, byte(channel), byte(m[3][0] - '0')}
	st := s.get(key) // 获取一个stream对象
	// 得到历史Frames列表，Frame通道，和active标识(当前流是否可用)
	history, ch, active := st.subscribe()
	defer st.unsubscribe(ch)
	if !active {
		s.invite(key)
	}
	// 观众可能先于设备接入；最多等待 15 秒取得参数集和关键帧。
	var first Frame
	if len(history) > 0 {
		first = history[0]
	} else {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		for first.Video == nil {
			select {
			case f, ok := <-ch:
				if !ok {
					http.Error(w, "stream not ready", http.StatusServiceUnavailable)
					return
				}
				if f.Key {
					first = f
				}
			case <-timer.C:
				http.Error(w, "stream not ready", http.StatusServiceUnavailable)
				return
			case <-r.Context().Done():
				return
			}
		}
	}
	w.Header().Set("Content-Type", "video/x-flv")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(flv.Header); err != nil {
		return
	}
	flusher, _ := w.(http.Flusher)
	var version uint64
	write := func(f Frame) error {
		// 参数集变化时先写序列头，随后再写该版本的视频帧。
		if version != f.Version {
			if _, err := w.Write(f.Sequence); err != nil {
				return err
			}
			version = f.Version
		}
		if _, err := w.Write(f.Video); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	// 单次写入设定期限，避免慢观众长期占住连接。
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := write(first); err != nil {
		return
	}
	for _, f := range history[1:] {
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if write(f) != nil {
			return
		}
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				return
			}
			if f.Version != version && !f.Key {
				continue
			}
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if write(f) != nil {
				return
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(15 * time.Second)
		case <-timer.C:
			return
		case <-r.Context().Done():
			return
		}
	}
}

// invite 在流未就绪时按原 Python 请求体调用 9101 接口，并合并同路重试任务。
func (s *Server) invite(key Key) {
	if s.cfg.InviteURL == "" || s.cfg.InviteRetries == 0 {
		return
	}
	s.mu.Lock()
	if s.inviting[key] {
		s.mu.Unlock()
		return
	}
	s.inviting[key] = true
	s.mu.Unlock()
	go func() {
		defer func() { s.mu.Lock(); delete(s.inviting, key); s.mu.Unlock() }()
		for i := 0; i < s.cfg.InviteRetries; i++ {
			st := s.get(key)
			st.mu.Lock()
			active := (st.owner != 0)
			st.mu.Unlock()
			if active {
				return
			}
			body := map[string]any{"clientId": key.Phone,
				"channelNo": key.Channel}
			if s.cfg.StreamIP != "" {
				body["ip"] = s.cfg.StreamIP
			}
			data, _ := json.Marshal(body)
			resp, err := s.httpClient.Post(s.cfg.InviteURL,
				"application/json",
				bytes.NewReader(data))
			if err != nil {
				log.Printf("invite %v: error!!!  %v", key, err)
			} else {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				if resp.StatusCode/100 != 2 {
					log.Printf("invite %v: HTTP %d", key, resp.StatusCode)
				}
			}
			if i+1 < s.cfg.InviteRetries {
				time.Sleep(4 * time.Second)
			}
		}
	}()
}
