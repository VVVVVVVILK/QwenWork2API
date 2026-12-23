package usage

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"

	"qwenwork2api/internal/protocol"
)

// UsageSnapshot 表示从单次上游流式/非流式响应中提取出的真实 Token 用量。
type UsageSnapshot struct {
	InputTokens  int64
	OutputTokens int64
	CachedTokens int64
	TotalTokens  int64
	HasUsage     bool
}

const maxSnifferLineBytes = 1 * 1024 * 1024 // 单行硬上限 1MB，防止超长无换行行无限增长内存

// SSESniffer 对上游 SSE 字节流进行零阻塞、轻量级实时 usage 嗅探（支持 OpenAI Chat / Anthropic / Responses 三协议）。
type SSESniffer struct {
	proto       protocol.APIProtocol
	buf         []byte
	discardLine bool

	// 汇总状态（适配 Anthropic message_start + message_delta 分段上报）
	inTok       int64
	outTok      int64
	cacheRead   int64
	cacheCreate int64
	totalTok    int64
	hasUsage    bool
	sawBytes    bool
}

// NewSSESniffer 创建协议感知的 SSE Usage 嗅探器。
func NewSSESniffer(proto protocol.APIProtocol) *SSESniffer {
	return &SSESniffer{proto: proto}
}

// Feed 喂入一段原始 SSE 字节流，边透传边按行检查带有 "usage" 的数据帧。
func (s *SSESniffer) Feed(p []byte) {
	if len(p) == 0 {
		return
	}
	s.sawBytes = true

	for len(p) > 0 {
		if s.discardLine {
			idx := bytes.IndexByte(p, '\n')
			if idx < 0 {
				return
			}
			p = p[idx+1:]
			s.discardLine = false
			continue
		}

		idx := bytes.IndexByte(p, '\n')
		if idx >= 0 {
			segment := p[:idx]
			p = p[idx+1:]
			if len(s.buf)+len(segment) > maxSnifferLineBytes {
				s.resetBuf()
				continue
			}
			if len(s.buf) == 0 {
				s.processLine(bytes.TrimRight(segment, "\r"))
			} else {
				s.buf = append(s.buf, segment...)
				s.processLine(bytes.TrimRight(s.buf, "\r"))
				s.resetBuf()
			}
			continue
		}

		if len(s.buf)+len(p) > maxSnifferLineBytes {
			s.resetBuf()
			s.discardLine = true
			return
		}
		s.buf = append(s.buf, p...)
		return
	}
}

func (s *SSESniffer) resetBuf() {
	if cap(s.buf) > 64*1024 {
		s.buf = nil
	} else {
		s.buf = s.buf[:0]
	}
}

// Finish 刷新尾部缓冲并返回提取到的用量快照。
func (s *SSESniffer) Finish() UsageSnapshot {
	if !s.discardLine && len(s.buf) > 0 {
		s.processLine(bytes.TrimRight(s.buf, "\r"))
	}
	s.discardLine = false
	s.buf = nil
	return s.Snapshot()
}

// Snapshot 返回当前已累计的用量快照。
func (s *SSESniffer) Snapshot() UsageSnapshot {
	in := s.inTok
	if s.proto == protocol.ProtocolAnthropic {
		in = s.inTok + s.cacheRead + s.cacheCreate
	}
	out := s.outTok
	cached := s.cacheRead
	total := s.totalTok
	if total <= 0 || s.proto == protocol.ProtocolAnthropic {
		total = in + out
	}
	return UsageSnapshot{
		InputTokens:  in,
		OutputTokens: out,
		CachedTokens: cached,
		TotalTokens:  total,
		HasUsage:     s.hasUsage,
	}
}

// SawBytes 返回是否至少收到过上游响应字节。
func (s *SSESniffer) SawBytes() bool {
	return s.sawBytes
}

func (s *SSESniffer) processLine(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		trimmed = bytes.TrimSpace(trimmed[5:])
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}
	// 快速路径：不含 "usage" 字样的普通文本 delta 直接跳过 JSON 解析
	if !bytes.Contains(trimmed, []byte(`"usage"`)) {
		return
	}
	s.ParseJSONPayload(trimmed)
}

// ParseJSONPayload 解析单条含 usage 的 JSON 帧（同样可用于非流式 JSON 响应）。
func (s *SSESniffer) ParseJSONPayload(raw []byte) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return
	}

	switch s.proto {
	case protocol.ProtocolAnthropic:
		s.parseAnthropicEvent(root)
	case protocol.ProtocolOpenAIResponses:
		s.parseResponsesEvent(root)
	default:
		s.parseOpenAIChatEvent(root)
	}
}

func (s *SSESniffer) parseOpenAIChatEvent(root map[string]any) {
	u, ok := root["usage"].(map[string]any)
	if !ok || u == nil {
		return
	}
	pt := int64Val(u["prompt_tokens"])
	if pt == 0 {
		pt = int64Val(u["input_tokens"])
	}
	ct := int64Val(u["completion_tokens"])
	if ct == 0 {
		ct = int64Val(u["output_tokens"])
	}
	tt := int64Val(u["total_tokens"])
	var cached int64
	if det, okD := u["prompt_tokens_details"].(map[string]any); okD && det != nil {
		cached = int64Val(det["cached_tokens"])
	}
	if cached == 0 {
		if det, okD := u["input_tokens_details"].(map[string]any); okD && det != nil {
			cached = int64Val(det["cached_tokens"])
		}
	}
	if pt > 0 || ct > 0 || tt > 0 || cached > 0 {
		s.inTok = pt
		s.outTok = ct
		s.cacheRead = cached
		if tt > 0 {
			s.totalTok = tt
		} else {
			s.totalTok = pt + ct
		}
		s.hasUsage = true
	}
}

func (s *SSESniffer) parseAnthropicEvent(root map[string]any) {
	// 1. message_start: {"type":"message_start","message":{"usage":{...}}}
	if msg, ok := root["message"].(map[string]any); ok && msg != nil {
		if u, okU := msg["usage"].(map[string]any); okU && u != nil {
			s.applyAnthropicUsageMap(u)
		}
	}
	// 2. message_delta / 非流式响应: {"usage":{...}}
	if u, okU := root["usage"].(map[string]any); okU && u != nil {
		s.applyAnthropicUsageMap(u)
	}
}

func (s *SSESniffer) applyAnthropicUsageMap(u map[string]any) {
	if v := int64Val(u["input_tokens"]); v > 0 {
		s.inTok = v
		s.hasUsage = true
	}
	if v := int64Val(u["output_tokens"]); v > 0 {
		s.outTok = v
		s.hasUsage = true
	}
	if v := int64Val(u["cache_read_input_tokens"]); v > 0 {
		s.cacheRead = v
		s.hasUsage = true
	}
	if v := int64Val(u["cache_creation_input_tokens"]); v > 0 {
		s.cacheCreate = v
		s.hasUsage = true
	}
}

func (s *SSESniffer) parseResponsesEvent(root map[string]any) {
	// response.completed / response.incomplete 嵌套在 response.usage 下
	if respObj, ok := root["response"].(map[string]any); ok && respObj != nil {
		if u, okU := respObj["usage"].(map[string]any); okU && u != nil {
			s.applyResponsesUsageMap(u)
			return
		}
	}
	// 非流式或顶层 usage
	if u, okU := root["usage"].(map[string]any); okU && u != nil {
		s.applyResponsesUsageMap(u)
	}
}

func (s *SSESniffer) applyResponsesUsageMap(u map[string]any) {
	in := int64Val(u["input_tokens"])
	if in == 0 {
		in = int64Val(u["prompt_tokens"])
	}
	out := int64Val(u["output_tokens"])
	if out == 0 {
		out = int64Val(u["completion_tokens"])
	}
	tt := int64Val(u["total_tokens"])
	var cached int64
	if det, okD := u["input_tokens_details"].(map[string]any); okD && det != nil {
		cached = int64Val(det["cached_tokens"])
	}
	if cached == 0 {
		if det, okD := u["prompt_tokens_details"].(map[string]any); okD && det != nil {
			cached = int64Val(det["cached_tokens"])
		}
	}
	if in > 0 || out > 0 || tt > 0 || cached > 0 {
		s.inTok = in
		s.outTok = out
		s.cacheRead = cached
		if tt > 0 {
			s.totalTok = tt
		} else {
			s.totalTok = in + out
		}
		s.hasUsage = true
	}
}

// SniffReadCloser 包装上游响应流，在正常读取/透传过程中同步嗅探 Usage，并在流结束（EOF 或 Close）时触发一次回调。
type SniffReadCloser struct {
	src      io.ReadCloser
	mu       sync.Mutex
	sniffer  *SSESniffer
	closed   bool
	onFinish func(snap UsageSnapshot, sawBytes bool)
	once     sync.Once
}

// WrapReadCloser 构造不阻塞流式转发的 Usage 嗅探 ReadCloser。
func WrapReadCloser(src io.ReadCloser, proto protocol.APIProtocol, onFinish func(snap UsageSnapshot, sawBytes bool)) io.ReadCloser {
	if src == nil || onFinish == nil {
		return src
	}
	return &SniffReadCloser{
		src:      src,
		sniffer:  NewSSESniffer(proto),
		onFinish: onFinish,
	}
}

func (r *SniffReadCloser) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		r.mu.Lock()
		if !r.closed {
			r.sniffer.Feed(p[:n])
		}
		r.mu.Unlock()
	}
	if err == io.EOF {
		r.finalize()
	}
	return n, err
}

func (r *SniffReadCloser) Close() error {
	closeErr := r.src.Close()
	r.finalize()
	return closeErr
}

func (r *SniffReadCloser) finalize() {
	r.once.Do(func() {
		r.mu.Lock()
		r.closed = true
		snap := r.sniffer.Finish()
		sawBytes := r.sniffer.SawBytes()
		r.mu.Unlock()
		r.onFinish(snap, sawBytes)
	})
}

func int64Val(v any) int64 {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return int64(n)
		}
	case int64:
		if n > 0 {
			return n
		}
	case int:
		if n > 0 {
			return int64(n)
		}
	case json.Number:
		if i, err := n.Int64(); err == nil && i > 0 {
			return i
		}
	case string:
		s := strings.TrimSpace(n)
		if i, err := json.Number(s).Int64(); err == nil && i > 0 {
			return i
		}
	}
	return 0
}
