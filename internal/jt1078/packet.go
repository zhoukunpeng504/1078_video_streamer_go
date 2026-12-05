// Package jt1078 解析设备通过 TCP 发送的 JT/T 1078 媒体包，并重组视频帧。
package jt1078

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
)

// magic 是 JT/T 1078 包头的四字节同步标识。其是1078数据中中重要的一个标记。
// 在go中 byte和uint8是一样的， 其是别名关系。

var magic = []byte{0x30, 0x31, 0x63, 0x64}

// Packet 表示一个完整媒体包；Timestamp 使用设备提供的毫秒时间戳。
type Packet struct {
	Phone       string // 终端手机号，去除 BCD 编码的前导零。
	Channel     byte   // 设备通道号。
	PayloadType byte   // RTP PT；98 为 H.264，99 为 H.265。
	FrameType   byte   // 0/1/2 分别表示 I/P/B 视频帧。
	Fragment    byte   // 分包标志：0 完整、1 首包、2 中间包、3 尾包。
	Marker      bool   // RTP M 位，设备常用它标识一帧结束。
	Sequence    uint16 // RTP 包序号，用于检查分包是否连续。
	Timestamp   uint64
	Payload     []byte
}

// Reader 按包头声明的长度读取负载，而不是搜索下一个同步标识；
// 视频数据本身也可能包含与同步标识相同的字节。
type Reader struct {
	r *bufio.Reader
}

// NewReader 为一个 TCP 连接创建带缓冲的包读取器。缓冲为64kb
func NewReader(r io.Reader) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, 64*1024)}

}

// sync 丢弃同步标识之前的杂字节，并消费完整的 4 字节同步标识。
// 返回后 r.r 的下一个待读字节是包头偏移 4，即紧随标识的 RTP 头字段。
func (r *Reader) sync() error {
	var window [4]byte
	for {
		b, err := r.r.ReadByte()
		if err != nil {
			return err
		}
		copy(window[:3], window[1:]) // 实现一个左移效果
		window[3] = b
		if bytes.Equal(window[:], magic) {
			return nil
		}
	}
}

// Read 从字节流中读取一个完整包；无效的手机号或分包标志会被跳过。
func (r *Reader) Read() (Packet, error) {
	for {
		// sync 已读掉偏移 0～3 的同步头；后续读取仍使用同一个 bufio.Reader。
		// 即使底层 TCP 数据被预读到缓冲区，ReadFull 也会从偏移 4 继续读取。
		if err := r.sync(); err != nil {
			return Packet{}, err
		}

		// 先读取固定的 RTP 字段和前 6 字节手机号。
		// 与 Python 版一致，手机号前 4 字节全零时按 10 字节扩展格式解析。
		base := make([]byte, 10) // 包头偏移 4～13：4 字节 RTP 字段(好像是控制信息和包序号)
		// + 前 6 字节手机号。
		if _, err := io.ReadFull(r.r, base); err != nil {
			return Packet{}, err
		}
		// base[4:8] 对应包头偏移 8～11，即手机号的前 4 字节。
		// 与 Python 版相同：这 4 字节全零时，按 10 字节手机号处理。
		phoneLen := 6
		if bytes.Equal(base[4:8], []byte{0, 0, 0, 0}) {
			phoneLen = 10
		}

		// 6 字节模式读取偏移 14～15；10 字节模式读取偏移 14～19。
		// 随后的 tail 分别从偏移 16 或 20 开始。
		rest := make([]byte, phoneLen-6+2)
		if _, err := io.ReadFull(r.r, rest); err != nil {
			return Packet{}, err
		}
		header := append(append([]byte{}, magic...), base...)
		header = append(header, rest...)
		//上述代码把  []byte{0x30, 0x31, 0x63, 0x64} 、RTP的手机号的前面4个字节、
		//          手机号部分(6或10个字节)、手机号后面的两个字节(逻辑通道号，数据类型及分包标记)。
		//          全部组合到header中。

		frameType := header[9+phoneLen] >> 4 // 数据类型
		// 分包标记 0x00是完整包 0x01首包  0x02 最后一个分包  0x03 中间的分包
		fragment := header[9+phoneLen] & 0x0f
		// 视频包在 8 字节时间戳后有两个 2 字节帧间隔  还有一个2字节的payload长度；
		// 音频和透传包没有帧间隔，所以包头比视频包短 4 字节。其结构是：8 字节时间戳 + 2字节的payload长度
		tailLen := 10
		if frameType <= 2 { // 如果是视频帧，尾部长度是14
			tailLen = 14
		}
		tail := make([]byte, tailLen)
		if _, err := io.ReadFull(r.r, tail); err != nil {
			return Packet{}, err
		}
		// 获取 payload 长度
		length := int(binary.BigEndian.Uint16(tail[tailLen-2:]))
		payload := make([]byte, length)
		if _, err := io.ReadFull(r.r, payload); err != nil {
			return Packet{}, err
		}
		// 获取到真实的手机号， 左侧的0自动去掉。
		phone := bcdString(header[8 : 8+phoneLen])
		if phone == "" || fragment > 3 {
			continue
		}
		return Packet{
			Phone:       phone,
			Channel:     header[8+phoneLen], // 通道编号
			PayloadType: header[5] & 0x7f,   // 可以从中获取到编码信息0x98是h264 0x99是h265
			// 1是G.721   2是G.722  3是G.723  ...
			FrameType: frameType,                            // 比如 0（关键帧）  1  2 是视频帧
			Fragment:  fragment,                             // 分包类型  0x00是完整包  0x01首包  0x02 最后一个分包  0x03 中间的分包
			Marker:    header[5]&0x80 != 0,                  // M标记， 其和Fragment有一些重复。Fragment的信息更丰富一些
			Sequence:  binary.BigEndian.Uint16(header[6:8]), // 包序列号
			Timestamp: binary.BigEndian.Uint64(tail[:8]),    // 时间戳
			Payload:   payload,                              //负载
		}, nil
	}
}

// bcdString 将手机号的 BCD 字节转换为播放 URL 使用的字符串。
func bcdString(data []byte) string {
	const hex = "0123456789abcdef"
	var b strings.Builder
	for _, v := range data {
		b.WriteByte(hex[v>>4])
		b.WriteByte(hex[v&15])
	}
	return strings.TrimLeft(b.String(), "0")
}

// ErrSequence 表示同一帧的分包序号不连续，当前帧必须丢弃。
var ErrSequence = errors.New("JT1078 fragment sequence discontinuity")

// Assembler 为一个 TCP 收流连接缓存正在拼接的视频帧。
// 分包丢失或流标识变化时清空缓存，避免把损坏帧交给 FLV 封装器。
type Assembler struct {
	data      []byte
	phone     string
	channel   byte
	codec     byte
	timestamp uint64
	key       bool
	seq       uint16
	active    bool
}

// Frame 是已拼接完成的 H.264/H.265 视频访问单元。
type Frame struct {
	Phone     string
	Channel   byte
	Codec     byte
	Timestamp uint64
	Key       bool // 设备声明的 I 帧标志；服务端还会按 NALU 类型复核。
	Data      []byte
}

// Push 按分包标志和 RTP M 位组帧；未收齐时返回 nil。
func (a *Assembler) Push(p Packet) (*Frame, error) {
	// 只处理 h264/h265的视频帧， 其他的直接抛弃
	if p.FrameType > 2 || (p.PayloadType != 98 && p.PayloadType != 99) {
		return nil, nil
	}
	start := p.Fragment == 0 || p.Fragment == 1
	// 新帧开始或包的流标识发生变化时，舍弃尚未完成的旧帧。
	if start || (a.active && (a.phone != p.Phone || a.channel != p.Channel || a.codec != p.PayloadType || a.timestamp != p.Timestamp)) {
		a.data = a.data[:0] // 通过创建一个空切片然后赋值过去，清空数据
		a.active = false
	}
	if !a.active {
		// 这个IF 一般不会触发
		if p.Fragment == 2 || p.Fragment == 3 {
			return nil, nil
		}
		a.phone, a.channel, a.codec, a.timestamp = p.Phone, p.Channel, p.PayloadType, p.Timestamp
		a.key, a.active = (p.FrameType == 0), true
	} else if p.Sequence != a.seq+1 {
		// TCP 保证字节顺序，但设备仍可能漏发某个 RTP 序号。
		a.data = a.data[:0]
		a.active = false
		return nil, ErrSequence
	}
	if len(a.data)+len(p.Payload) > 8*1024*1024 {
		// 限制异常输入占用的内存，超过上限后等待下一帧。
		a.data = a.data[:0]
		a.active = false
		return nil, errors.New("JT1078 frame exceeds 8 MiB")
	}
	a.seq = p.Sequence
	a.data = append(a.data, p.Payload...)
	if p.Fragment != 0 && p.Fragment != 3 && !p.Marker {
		return nil, nil
	}
	// 返回一帧的完整数据
	f := &Frame{Phone: a.phone,
		Channel:   a.channel,
		Codec:     a.codec,
		Timestamp: a.timestamp,
		Key:       a.key,
		Data:      append([]byte(nil), a.data...)}
	a.data = a.data[:0]
	a.active = false
	return f, nil
}
