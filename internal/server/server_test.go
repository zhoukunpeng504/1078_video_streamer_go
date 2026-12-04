// 本文件验证内存分发、TCP 到 HTTP-FLV 的完整路径及 9101 请求格式。
package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zhoukunpeng504/1078_video_streamer_go/internal/jt1078"
)

// TestHTTPFLVStartsAtCachedKeyframe 验证新观众从缓存的关键帧立即起播。
func TestHTTPFLVStartsAtCachedKeyframe(t *testing.T) {
	s := New(Config{})
	key := Key{Phone: "13912345678", Channel: 1, StreamType: 0}
	st := s.get(key)
	data := []byte{0, 0, 0, 1, 0x67, 0x42, 0, 0x1e, 0x80, 0, 0, 1, 0x68, 0xce, 0x06, 0xe2, 0, 0, 1, 0x65, 0x88, 0x84}
	st.publish(1, &jt1078.Frame{Phone: key.Phone, Channel: key.Channel, Codec: 98, Timestamp: 1234, Key: true, Data: data})
	if len(st.gop) != 1 {
		t.Fatal("keyframe not cached")
	}
	server := httptest.NewServer(s)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/live/13912345678_1_0.live.flv", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "video/x-flv" {
		t.Fatalf("response: %d %v", resp.StatusCode, resp.Header)
	}
	got := make([]byte, 13+11+5+11)
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got[:13], []byte{'F', 'L', 'V', 1, 1, 0, 0, 0, 9, 0, 0, 0, 0}) {
		t.Fatalf("FLV header: %x", got[:13])
	}
	if got[13] != 9 || got[24] != 0x17 || got[25] != 0 {
		t.Fatalf("AVC sequence header: %x", got[13:])
	}
}

// TestTCPPacketToHTTPFLV 用模拟设备连接检查收包、组帧和播放输出。
func TestTCPPacketToHTTPFLV(t *testing.T) {
	s := New(Config{})
	serverSide, deviceSide := net.Pipe()
	defer deviceSide.Close()
	go s.receive(serverSide, 0)
	data := []byte{0, 0, 0, 1, 0x67, 0x42, 0, 0x1e, 0x80, 0, 0, 1, 0x68, 0xce, 0x06, 0xe2, 0, 0, 1, 0x65, 0x88, 0x84}
	packet := []byte{0x30, 0x31, 0x63, 0x64, 0x81, 0x80 | 98, 0, 1, 0x01, 0x39, 0x12, 0x34, 0x56, 0x78, 1, 0}
	packet = binary.BigEndian.AppendUint64(packet, 1234)
	packet = binary.BigEndian.AppendUint16(packet, 0)
	packet = binary.BigEndian.AppendUint16(packet, 40)
	packet = binary.BigEndian.AppendUint16(packet, uint16(len(data)))
	packet = append(packet, data...)
	if _, err := deviceSide.Write(packet); err != nil {
		t.Fatal(err)
	}
	st := s.get(Key{"13912345678", 1, 0})
	deadline := time.Now().Add(time.Second)
	for {
		st.mu.Lock()
		ready := len(st.gop) != 0
		st.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("TCP frame was not published")
		}
		time.Sleep(time.Millisecond)
	}
	httpServer := httptest.NewServer(s)
	defer httpServer.Close()
	resp, err := httpServer.Client().Get(httpServer.URL + "/live/13912345678_1_0.live.flv")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	buf := make([]byte, 26)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf[:3], []byte("FLV")) || buf[24] != 0x17 || buf[25] != 0 {
		t.Fatalf("FLV prefix %x", buf)
	}
}

// TestInviteUsesPythonRequestFields 验证向 JT/T 808 平台发送的 JSON 字段与 Python 版一致。
func TestInviteUsesPythonRequestFields(t *testing.T) {
	requests := make(chan map[string]any, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request: %s %v", r.Method, r.Header)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests <- body
	}))
	defer api.Close()
	s := New(Config{InviteURL: api.URL, StreamIP: "192.0.2.10", InviteRetries: 1})
	s.invite(Key{"13912345678", 1, 0})
	select {
	case body := <-requests:
		if body["clientId"] != "13912345678" || body["channelNo"] != float64(1) || body["ip"] != "192.0.2.10" {
			t.Fatalf("body: %v", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("invite not sent")
	}
}

// TestInProcessFanoutSharesEncodedTags 验证多个观众共享同一份不可变 FLV 数据。
func TestInProcessFanoutSharesEncodedTags(t *testing.T) {
	st := newStream()
	_, first, _ := st.subscribe()
	defer st.unsubscribe(first)
	_, second, _ := st.subscribe()
	defer st.unsubscribe(second)
	data := []byte{0, 0, 0, 1, 0x67, 0x42, 0, 0x1e, 0x80, 0, 0, 1, 0x68, 0xce, 0x06, 0xe2, 0, 0, 1, 0x65, 0x88, 0x84}
	st.publish(7, &jt1078.Frame{Phone: "13912345678", Channel: 1, Codec: 98, Timestamp: 100, Data: data})
	a, b := <-first, <-second
	if len(a.Video) == 0 || len(a.Sequence) == 0 || &a.Video[0] != &b.Video[0] || &a.Sequence[0] != &b.Sequence[0] {
		t.Fatal("subscribers did not receive the same immutable FLV tags")
	}
	if len(st.gop) != 1 || &st.gop[0].Video[0] != &a.Video[0] {
		t.Fatal("GOP cache duplicated the encoded tag")
	}
}
