// 本文件检查 AVC/HEVC 参数集、序列头和视频 Tag 的关键字节。
package flv

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// TestH264FLVTags 验证 H.264 参数集进入序列头，IDR 帧进入视频 Tag。
func TestH264FLVTags(t *testing.T) {
	sps := []byte{0x67, 0x42, 0, 0x1e, 0x80}
	pps := []byte{0x68, 0xce, 0x06, 0xe2}
	idr := []byte{0x65, 0x88, 0x84}
	annexb := append(append(append([]byte{0, 0, 0, 1}, sps...), 0, 0, 1), pps...)
	annexb = append(append(annexb, 0, 0, 1), idr...)
	nalus, err := SplitNALUs(annexb)
	if err != nil || len(nalus) != 3 {
		t.Fatalf("split: %d %v", len(nalus), err)
	}
	var p Parameters
	p.Update(H264, nalus)
	if !p.Ready(H264) || !IsKey(H264, nalus) {
		t.Fatal("parameter/key detection")
	}
	seq, err := SequenceTag(H264, p, 0)
	if err != nil || seq[0] != 9 || seq[11] != 0x17 || seq[12] != 0 {
		t.Fatalf("sequence: %x %v", seq, err)
	}
	video := VideoTag(H264, 123, true, nalus)
	if video[11] != 0x17 || video[12] != 1 || binary.BigEndian.Uint32(video[len(video)-4:]) != uint32(len(video)-4) {
		t.Fatalf("video: %x", video)
	}
	if !bytes.Contains(video, idr) || bytes.Contains(video, sps) {
		t.Fatalf("video NALUs: %x", video)
	}
}

// TestH265EnhancedHeader 验证 H.265 使用 Enhanced FLV 的 hvc1 标识。
func TestH265EnhancedHeader(t *testing.T) {
	p := Parameters{VPS: []byte{0x40, 1, 0}, SPS: []byte{0x42, 1, 1, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, PPS: []byte{0x44, 1, 0}}
	seq, err := SequenceTag(H265, p, 0)
	if err != nil {
		t.Fatal(err)
	}
	if seq[11] != 0x90 || !bytes.Equal(seq[12:16], []byte("hvc1")) || seq[16] != 1 {
		t.Fatalf("HEVC sequence: %x", seq)
	}
	video := VideoTag(H265, 10, true, [][]byte{{0x26, 1, 0xaa}})
	if video[11] != 0x93 || !bytes.Equal(video[12:16], []byte("hvc1")) {
		t.Fatalf("HEVC frame: %x", video)
	}
}
