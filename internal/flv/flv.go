// Package flv 将 H.264/H.265 视频帧封装为 HTTP-FLV 所需的字节格式。
// 本包只处理封装，不解码或转码视频。
package flv

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// Codec 沿用 JT/T 1078 的 RTP 负载类型编号。
type Codec byte

const (
	H264 Codec = 98 // JT/T 1078 中 H.264 的 RTP PT。
	H265 Codec = 99 // JT/T 1078 中 H.265 的 RTP PT。
)

// Header 是仅包含视频的 FLV 文件头及 PreviousTagSize0。
var Header = []byte{'F', 'L', 'V', 1, 1, 0, 0, 0, 9, 0, 0, 0, 0}

// SplitNALUs 同时接受 Annex B 起始码和 4 字节大端长度前缀的 NALU。
// 返回的切片引用输入缓冲区，调用方需保证输入在使用期间不被修改。
func SplitNALUs(data []byte) ([][]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty access unit")
	}
	if start, n := startCode(data, 0); start >= 0 && start < 4 {
		// Annex B 中每个 NALU 由 00 00 01 或 00 00 00 01 分隔。
		var out [][]byte
		for start >= 0 {
			begin := start + n
			next, nextLen := startCode(data, begin)
			end := len(data)
			if next >= 0 {
				end = next
			}
			for end > begin && data[end-1] == 0 {
				end--
			}
			if end > begin {
				out = append(out, data[begin:end])
			}
			start, n = next, nextLen
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	var out [][]byte
	// 未找到起始码时按 AVCC/HVCC 的长度前缀格式处理。
	for len(data) >= 4 {
		n := int(binary.BigEndian.Uint32(data[:4]))
		data = data[4:]
		if n == 0 || n > len(data) {
			return nil, errors.New("invalid NALU length")
		}
		out = append(out, data[:n])
		data = data[n:]
	}
	if len(data) != 0 || len(out) == 0 {
		return nil, errors.New("invalid NALU framing")
	}
	return out, nil
}

// startCode 返回下一个 Annex B 起始码的位置和长度。
func startCode(data []byte, at int) (int, int) {
	for i := at; i+3 <= len(data); i++ {
		if data[i] == 0 && data[i+1] == 0 {
			if data[i+2] == 1 {
				return i, 3
			}
			if i+3 < len(data) && data[i+2] == 0 && data[i+3] == 1 {
				return i, 4
			}
		}
	}
	return -1, 0
}

// Parameters 保存一路视频最新的解码参数集；H.264 只使用 SPS/PPS。
type Parameters struct {
	VPS []byte
	SPS []byte
	PPS []byte
}

// Update 从视频帧提取参数集，内容变化时复制保存并返回 true。
func (p *Parameters) Update(codec Codec, nalus [][]byte) bool {
	changed := false
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		var target *[]byte
		if codec == H264 {
			switch n[0] & 31 {
			case 7:
				target = &p.SPS
			case 8:
				target = &p.PPS
			}
		} else if codec == H265 && len(n) >= 2 {
			switch (n[0] >> 1) & 63 {
			case 32:
				target = &p.VPS
			case 33:
				target = &p.SPS
			case 34:
				target = &p.PPS
			}
		}
		if target != nil && !bytes.Equal(*target, n) {
			*target = bytes.Clone(n)
			changed = true
		}
	}
	return changed
}

// Ready 判断是否已收齐构造对应编码序列头所需的参数集。
func (p Parameters) Ready(codec Codec) bool {
	if len(p.SPS) == 0 || len(p.PPS) == 0 {
		return false
	}
	return codec == H264 || len(p.VPS) != 0
}

// IsKey 根据 NALU 类型识别可独立解码的关键帧，不依赖设备上报的帧类型。
func IsKey(codec Codec, nalus [][]byte) bool {
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		if codec == H264 && n[0]&31 == 5 {
			return true
		}
		if codec == H265 && len(n) > 1 {
			t := (n[0] >> 1) & 63
			if t >= 16 && t <= 21 {
				return true
			}
		}
	}
	return false
}

// SequenceTag 生成播放器初始化解码器所需的视频序列头 FLV Tag。
func SequenceTag(codec Codec, p Parameters, timestamp uint32) ([]byte, error) {
	if !p.Ready(codec) {
		return nil, errors.New("decoder parameter sets incomplete")
	}
	if codec == H264 {
		// AVCDecoderConfigurationRecord 从 SPS 取 profile、兼容标志和 level。
		if len(p.SPS) < 4 {
			return nil, errors.New("short H.264 SPS")
		}
		if len(p.SPS) > 65535 || len(p.PPS) > 65535 {
			return nil, errors.New("H.264 parameter set too large")
		}
		config := []byte{1, p.SPS[1], p.SPS[2], p.SPS[3], 0xff, 0xe1}
		config = appendNalu16(config, p.SPS)
		config = append(config, 1)
		config = appendNalu16(config, p.PPS)
		return tag(9, timestamp, append([]byte{0x17, 0, 0, 0, 0}, config...)), nil
	}
	config, err := hevcConfig(p)
	if err != nil {
		return nil, err
	}
	// Enhanced FLV：扩展头 + 关键帧 + 序列开始包，编码标识为 hvc1。
	return tag(9, timestamp, append([]byte{0x90, 'h', 'v', 'c', '1'}, config...)), nil
}

// VideoTag 将一个访问单元的 NALU 写成 FLV 视频 Tag，包含 PreviousTagSize。
// VPS/SPS/PPS 已在序列头内下发，不再重复放入视频帧负载。
func VideoTag(codec Codec, timestamp uint32, key bool, nalus [][]byte) []byte {
	frameType := byte(2)
	if key {
		frameType = 1
	}
	var body []byte
	if codec == H264 {
		body = []byte{frameType<<4 | 7, 1, 0, 0, 0}
	} else {
		// PTS 与 DTS 相同，使用不携带合成时间偏移的 CodedFramesX 包类型。
		body = []byte{0x80 | frameType<<4 | 3, 'h', 'v', 'c', '1'}
	}
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		if codec == H264 && (n[0]&31 == 7 || n[0]&31 == 8 || n[0]&31 == 9) {
			continue
		}
		if codec == H265 && len(n) > 1 {
			t := (n[0] >> 1) & 63
			if t == 32 || t == 33 || t == 34 || t == 35 {
				continue
			}
		}
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(n)))
		body = append(body, size[:]...)
		body = append(body, n...)
	}
	return tag(9, timestamp, body)
}

// tag 写入 11 字节 FLV Tag 头、负载及末尾的 PreviousTagSize。
func tag(kind byte, timestamp uint32, body []byte) []byte {
	data := make([]byte, 11, 15+len(body))
	data[0] = kind
	put24(data[1:4], uint32(len(body)))
	put24(data[4:7], timestamp)
	data[7] = byte(timestamp >> 24)
	data = append(data, body...)
	var previous [4]byte
	binary.BigEndian.PutUint32(previous[:], uint32(11+len(body)))
	return append(data, previous[:]...)
}

// put24 以大端顺序写入 FLV 使用的 24 位整数。
func put24(dst []byte, v uint32) { dst[0], dst[1], dst[2] = byte(v>>16), byte(v>>8), byte(v) }

// appendNalu16 在参数集前写入 2 字节长度。
func appendNalu16(dst, n []byte) []byte {
	return append(append(dst, byte(len(n)>>8), byte(len(n))), n...)
}

// hevcConfig 使用 VPS/SPS/PPS 构造 HEVCDecoderConfigurationRecord。
// profile、tier、level 从 SPS 的 ProfileTierLevel 字段读取。
func hevcConfig(p Parameters) ([]byte, error) {
	if len(p.SPS) < 15 {
		return nil, errors.New("short H.265 SPS")
	}
	rbsp := unescape(p.SPS[2:])
	if len(rbsp) < 13 {
		return nil, errors.New("short H.265 SPS RBSP")
	}
	maxSubLayers := (rbsp[0] >> 1) & 7
	temporalNested := rbsp[0] & 1
	// 固定头包括版本、12 字节 PTL、空间分段、并行方式、色度格式、
	// 位深、帧率和时域层信息；尾部依次写入 VPS/SPS/PPS 数组。
	config := make([]byte, 23)
	config[0] = 1
	copy(config[1:13], rbsp[1:13])
	config[13], config[14] = 0xf0, 0
	config[15], config[16], config[17], config[18] = 0xfc, 0xfd, 0xf8, 0xf8
	if chroma, lumaDepth, chromaDepth, ok := hevcSPSFormat(rbsp, int(maxSubLayers)); ok {
		config[16] = 0xfc | byte(chroma)
		config[17] = 0xf8 | byte(lumaDepth)
		config[18] = 0xf8 | byte(chromaDepth)
	}
	config[21] = (maxSubLayers+1)<<3 | temporalNested<<2 | 3
	config[22] = 3
	for _, entry := range []struct {
		typ byte
		n   []byte
	}{{32, p.VPS}, {33, p.SPS}, {34, p.PPS}} {
		if len(entry.n) > 65535 {
			return nil, errors.New("H.265 parameter set too large")
		}
		config = append(config, 0x80|entry.typ, 0, 1)
		config = appendNalu16(config, entry.n)
	}
	return config, nil
}

// unescape 去掉防止误识别起始码的 0x03 字节，得到 SPS 的 RBSP。
func unescape(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if i >= 2 && data[i] == 3 && data[i-1] == 0 && data[i-2] == 0 {
			continue
		}
		out = append(out, data[i])
	}
	return out
}

// bits 读取 RBSP 中不按字节对齐的字段。
type bits struct {
	data []byte
	pos  int // 已读取的比特数，从最高位开始计数。
}

// read 按位读取最多 32 位，数据不足时返回 false。
func (b *bits) read(n int) (uint32, bool) {
	if n < 0 || n > 32 || b.pos+n > len(b.data)*8 {
		return 0, false
	}
	var v uint32
	for i := 0; i < n; i++ {
		v = v<<1 | uint32(b.data[b.pos/8]>>(7-b.pos%8)&1)
		b.pos++
	}
	return v, true
}

// skip 跳过指定数量的比特，分段读取以支持超过 32 位的字段。
func (b *bits) skip(n int) bool {
	for n > 0 {
		step := n
		if step > 32 {
			step = 32
		}
		if _, ok := b.read(step); !ok {
			return false
		}
		n -= step
	}
	return true
}

// ue 读取 H.26x 使用的无符号指数哥伦布码。
func (b *bits) ue() (uint32, bool) {
	zeros := 0
	for {
		bit, ok := b.read(1)
		if !ok || zeros > 31 {
			return 0, false
		}
		if bit != 0 {
			break
		}
		zeros++
	}
	suffix, ok := b.read(zeros)
	return (1 << zeros) - 1 + suffix, ok
}

// hevcSPSFormat 解析 hvcC 需要的色度格式及亮度/色度位深。
// SPS 不完整时调用方保留常见的 4:2:0、8 位默认值，原始参数集仍会下发。
func hevcSPSFormat(rbsp []byte, maxSubLayers int) (uint32, uint32, uint32, bool) {
	b := bits{data: rbsp}
	if !b.skip(8+96) || maxSubLayers > 7 {
		return 0, 0, 0, false
	}
	var profileFlags, levelFlags [7]uint32
	for i := 0; i < maxSubLayers; i++ {
		var ok bool
		if profileFlags[i], ok = b.read(1); !ok {
			return 0, 0, 0, false
		}
		if levelFlags[i], ok = b.read(1); !ok {
			return 0, 0, 0, false
		}
	}
	if maxSubLayers > 0 && !b.skip((8-maxSubLayers)*2) {
		return 0, 0, 0, false
	}
	for i := 0; i < maxSubLayers; i++ {
		if profileFlags[i] != 0 && !b.skip(88) {
			return 0, 0, 0, false
		}
		if levelFlags[i] != 0 && !b.skip(8) {
			return 0, 0, 0, false
		}
	}
	if _, ok := b.ue(); !ok {
		return 0, 0, 0, false
	} // SPS 参数集编号
	chroma, ok := b.ue()
	if !ok || chroma > 3 {
		return 0, 0, 0, false
	}
	if chroma == 3 && !b.skip(1) {
		return 0, 0, 0, false
	}
	for i := 0; i < 2; i++ {
		if _, ok = b.ue(); !ok {
			return 0, 0, 0, false
		}
	} // 跳过编码宽度和高度
	window, ok := b.read(1)
	if !ok {
		return 0, 0, 0, false
	}
	if window != 0 {
		for i := 0; i < 4; i++ {
			if _, ok = b.ue(); !ok {
				return 0, 0, 0, false
			}
		}
	}
	luma, ok := b.ue()
	if !ok || luma > 7 {
		return 0, 0, 0, false
	}
	chromaDepth, ok := b.ue()
	if !ok || chromaDepth > 7 {
		return 0, 0, 0, false
	}
	return chroma, luma, chromaDepth, true
}
