package mcpbridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// maxSSELineBytes 是上游应答单行上限。搜索类结果可达 MB 级，64MB 留足余量；
// 超限必须报明确错误而不是静默截断（截断的 JSON 会被当成协议错误更难排查）。
const maxSSELineBytes = 64 << 20

// DecodeBody 按 Content-Type 解码上游应答体，每条 JSON-RPC 消息交给 emit。
// text/event-stream：按 SSE 规范逐事件解析；application/json（或缺失类型）：整体
// 解析为单条消息；其它类型直接报错（不会把错误页当 JSON 解析）。
func DecodeBody(contentType string, r io.Reader, emit func(msg json.RawMessage)) error {
	if r == nil {
		return errors.New("上游应答体为 nil")
	}
	if emit == nil {
		return errors.New("emit 不能为 nil")
	}
	switch mediaType(contentType) {
	case "text/event-stream":
		return decodeSSE(r, emit)
	case "", "application/json":
		return decodeJSONBody(r, emit)
	default:
		return fmt.Errorf("不支持的上游应答内容类型 %q", mediaType(contentType))
	}
}

// mediaType 取 Content-Type 的分号前主体（转小写、去空白）。
func mediaType(contentType string) string {
	mt, _, _ := strings.Cut(contentType, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}

// decodeJSONBody 整体解析单条消息；空体（如 202）视为没有消息。
func decodeJSONBody(r io.Reader, emit func(json.RawMessage)) error {
	limited := io.LimitReader(r, maxSSELineBytes+1)
	b, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("读取上游应答体: %w", err)
	}
	if len(b) > maxSSELineBytes {
		return fmt.Errorf("上游应答体超过 %d 字节上限", maxSSELineBytes)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if !json.Valid(b) {
		return errors.New("上游应答体不是合法 JSON")
	}
	emit(json.RawMessage(b))
	return nil
}

// decodeSSE 按 SSE 规范解析：空行分隔事件；同一事件的多个 data 行以 "\n" 拼接；
// 注释行与 event/id/retry 字段忽略；流结束（含没有尾随空行）时处理最后一个事件。
func decodeSSE(r io.Reader, emit func(json.RawMessage)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var data []string
	dispatch := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		data = data[:0]
		if !json.Valid([]byte(payload)) {
			// 不把 payload 放进错误文本：上游内容不可控，避免密钥随错误进日志。
			return errors.New("SSE data 不是合法 JSON")
		}
		emit(json.RawMessage(payload))
		return nil
	}
	for {
		line, err := readSSELine(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		// 行尾兼容 CRLF 与 LF；'\r\n' 单独成行等价于空行。
		text := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		if text == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(text, ":") {
			continue // 注释/心跳行
		}
		field, value, ok := strings.Cut(text, ":")
		if !ok {
			field, value = text, "" // 无冒号的行按空值字段处理（SSE 规范）
		}
		value = strings.TrimPrefix(value, " ") // 去掉冒号后一个可选空格
		if field == "data" {
			data = append(data, value)
		}
	}
	return dispatch()
}

// readSSELine 读取一行原始字节（含行尾换行），单行超 maxSSELineBytes 立即报错，
// 避免无换行的恶意/异常流把内存撑爆后才检查。
func readSSELine(br *bufio.Reader) ([]byte, error) {
	var acc []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(acc)+len(chunk) > maxSSELineBytes {
			return nil, fmt.Errorf("SSE 单行超过 %d 字节上限", maxSSELineBytes)
		}
		acc = append(acc, chunk...)
		switch {
		case err == nil:
			return acc, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(acc) == 0 {
				return nil, io.EOF
			}
			return acc, nil // 流末尾没有换行的最后一行也要处理
		default:
			return nil, fmt.Errorf("读取 SSE 行: %w", err)
		}
	}
}
