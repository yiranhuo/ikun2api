package slotkernel

import (
	"fmt"
	"io"
)

// SSEWriter 是 Bridge 的最小写出接口（*http.ResponseWriter / gin ResponseWriter 包装均可满足）。
// 实现方负责把一条 event + data 编码成 `event: <event>\ndata: <data>\n\n` 并 flush。
type SSEWriter interface {
	WriteSSE(event string, data []byte) error
}

// SSEWriterFunc 让普通函数满足 SSEWriter（测试与轻量适配用）。
type SSEWriterFunc func(event string, data []byte) error

// WriteSSE 调用底层函数。
func (f SSEWriterFunc) WriteSSE(event string, data []byte) error { return f(event, data) }

// FormatSSE 返回一条标准 SSE 帧：`event: <event>\ndata: <data>\n\n`。
// data 原样写入（不换行、不加前缀）；调用方保证 data 本身不含裸换行（单行 JSON）。
func FormatSSE(event string, data []byte) []byte {
	out := make([]byte, 0, len("event: ")+len(event)+len("\ndata: ")+len(data)+2)
	out = append(out, "event: "...)
	out = append(out, event...)
	out = append(out, "\ndata: "...)
	out = append(out, data...)
	out = append(out, '\n', '\n')
	return out
}

// WriteSSETo 把一条 SSE 帧写到 w。data 按单行处理：如果 data 含换行，逐行加 `data: ` 前缀
// （SSE 规范：多行 data 由客户端用 \n 重新拼接）。空行被跳过。
func WriteSSETo(w io.Writer, event string, data []byte) error {
	if w == nil {
		return fmt.Errorf("slotkernel: nil SSE writer")
	}
	if len(data) == 0 || !hasNewline(data) {
		_, err := w.Write(FormatSSE(event, data))
		return err
	}
	var buf []byte
	buf = append(buf, "event: "...)
	buf = append(buf, event...)
	buf = append(buf, '\n')
	start := 0
	for i := 0; i <= len(data); i++ {
		if i == len(data) || data[i] == '\n' {
			line := data[start:i]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if len(line) > 0 {
				buf = append(buf, "data: "...)
				buf = append(buf, line...)
				buf = append(buf, '\n')
			}
			start = i + 1
		}
	}
	buf = append(buf, '\n')
	_, err := w.Write(buf)
	return err
}

func hasNewline(b []byte) bool {
	for _, c := range b {
		if c == '\n' || c == '\r' {
			return true
		}
	}
	return false
}
