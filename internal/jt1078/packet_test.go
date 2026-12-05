// 本文件使用手工构造的设备包验证拆包边界和分包重组规则。
package jt1078

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

// oneByteReader 模拟 TCP 每次只交付一个字节，验证缓冲读取器能跨多次 Read 拼包。
type oneByteReader struct{ source io.Reader }

func (r oneByteReader) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	return r.source.Read(dst[:1])
}

// packet 按 JT/T 1078 视频包字段顺序构造测试数据。
func packet(phone []byte, channel, frameType, fragment byte, seq uint16, payload []byte) []byte {
	b := append([]byte{}, magic...)
	b = append(b, 0x81, 0x80|98)
	b = binary.BigEndian.AppendUint16(b, seq)
	b = append(b, phone...)
	b = append(b, channel, frameType<<4|fragment)
	b = binary.BigEndian.AppendUint64(b, 1234)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint16(b, 40)
	b = binary.BigEndian.AppendUint16(b, uint16(len(payload)))
	return append(b, payload...)
}

// TestReadPacketBoundariesAndPhoneModes 验证负载内的同步标识不会误切包，且兼容两种手机号长度。
func TestReadPacketBoundariesAndPhoneModes(t *testing.T) {
	payload := []byte{1, 0x30, 0x31, 0x63, 0x64, 2}
	six := packet([]byte{0x01, 0x39, 0x12, 0x34, 0x56, 0x78}, 2, 0, 0, 7, payload)
	ten := packet([]byte{0, 0, 0, 0, 0, 0x01, 0x39, 0x12, 0x34, 0x56}, 3, 1, 0, 8, []byte{3})
	r := NewReader(bytes.NewReader(append(append([]byte{0xff}, six...), ten...)))
	p, err := r.Read()
	if err != nil {
		t.Fatal(err)
	}
	if p.Phone != "13912345678" || p.Channel != 2 || p.Sequence != 7 || !bytes.Equal(p.Payload, payload) {
		t.Fatalf("first packet: %+v", p)
	}
	p, err = r.Read()
	if err != nil {
		t.Fatal(err)
	}
	if p.Phone != "139123456" || p.Channel != 3 || p.Sequence != 8 {
		t.Fatalf("second packet: %+v", p)
	}
	if _, err = r.Read(); err != io.EOF {
		t.Fatalf("EOF = %v", err)
	}
}

// TestReadAfterSyncWithOneByteChunks 验证 sync 消费同步头后，ReadFull 从偏移 4 接着读取。
func TestReadAfterSyncWithOneByteChunks(t *testing.T) {
	firstPayload := []byte{0xaa, 0x30, 0x31, 0x63, 0x64, 0xbb}
	first := packet([]byte{0x01, 0x39, 0x12, 0x34, 0x56, 0x78}, 2, 0, 0, 0x1234, firstPayload)
	second := packet([]byte{0, 0, 0, 0, 0, 0x01, 0x39, 0x12, 0x34, 0x56}, 3, 1, 0, 0x1235, []byte{0xcc})
	data := append(append([]byte{0xff, 0xee}, first...), second...)
	r := NewReader(oneByteReader{source: bytes.NewReader(data)})

	p, err := r.Read()
	if err != nil {
		t.Fatal(err)
	}
	if p.Phone != "13912345678" || p.Channel != 2 || p.FrameType != 0 || p.Sequence != 0x1234 || p.Timestamp != 1234 || !bytes.Equal(p.Payload, firstPayload) {
		t.Fatalf("6 字节手机号包解析错误：%+v", p)
	}

	p, err = r.Read()
	if err != nil {
		t.Fatal(err)
	}
	if p.Phone != "139123456" || p.Channel != 3 || p.FrameType != 1 || p.Sequence != 0x1235 || !bytes.Equal(p.Payload, []byte{0xcc}) {
		t.Fatalf("10 字节手机号包解析错误：%+v", p)
	}
	if _, err := r.Read(); err != io.EOF {
		t.Fatalf("结束时应返回 EOF，实际为 %v", err)
	}
}

// TestAssemblerDropsMissingFragment 验证序号缺失时丢弃损坏帧，并能从下一帧恢复。
func TestAssemblerDropsMissingFragment(t *testing.T) {
	var a Assembler
	base := Packet{Phone: "13912345678", Channel: 1, PayloadType: 98, FrameType: 0, Fragment: 1, Sequence: 10, Timestamp: 100, Payload: []byte{1}}
	if f, err := a.Push(base); err != nil || f != nil {
		t.Fatalf("start: %v %v", f, err)
	}
	base.Fragment, base.Sequence, base.Payload = 3, 12, []byte{2}
	if f, err := a.Push(base); f != nil || err != ErrSequence {
		t.Fatalf("gap: %v %v", f, err)
	}
	base.Fragment, base.Sequence, base.Payload = 0, 13, []byte{3}
	f, err := a.Push(base)
	if err != nil || f == nil || !bytes.Equal(f.Data, []byte{3}) || !f.Key {
		t.Fatalf("recovery: %v %v", f, err)
	}
}
