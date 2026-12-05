package service

import (
	"encoding/binary"
	"strconv"
	"strings"

	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"
)

// xm 分支：strict 粘性会话的指纹与历史末尾校验（规则见 gateway_xm_strict_sticky.go）。
//
// 一次跳读遍历 messages，得到：
//   - opening（"fp:"）开场白：API Key ID + UA 产品名 + system 前 1KB + 第一条 user 的全部文本块；
//   - exchange（对话谱系 lineage）首轮问答：opening + 第一条 assistant 回复的规范化内容；
//   - 最后一条 / 倒数第二条 assistant 的回复指纹与明文前缀信息，用来校验历史末尾是不是本网关生成的。
// 哈希只碰这几个片段（每块前 2KB + 长度），与历史总长度无关。

const (
	xmStrictReplyPrefixBytes = 128
	xmStrictReplyKeep        = 64
)

// xmStrictAssistantInfo 一条 assistant 消息（请求历史里的，或上游回复截取的）的规范化摘要。
type xmStrictAssistantInfo struct {
	// fingerprint 回复指纹：规范化各部分（文本去首尾空白、空文本跳过、tool_use id，不含 thinking）的哈希；
	// 没有任何部分时为 ""。
	fingerprint string
	parts       []string
	hasText     bool
	hasTool     bool
	toolIDs     []string
	// firstText 第一个非空文本块（去首尾空白）；textLen 全部文本部分的总字节数。
	firstText string
	textLen   int
}

// xmStrictAssistantBuilder 按顺序收集一条 assistant 回复的文本块与工具调用，请求侧和截取侧共用。
type xmStrictAssistantBuilder struct {
	parts     []string
	toolIDs   []string
	hasTool   bool
	firstText string
	textLen   int
}

func (b *xmStrictAssistantBuilder) addText(s string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	b.textLen += len(s)
	if b.firstText == "" {
		b.firstText = s
	}
	b.parts = xmStrictAppendAssistantPart(b.parts, false, s)
}

func (b *xmStrictAssistantBuilder) addTool(id string) {
	b.hasTool = true
	if id != "" && len(b.toolIDs) < xmStrictFirstMaxBlocks {
		b.toolIDs = append(b.toolIDs, id)
	}
	b.parts = xmStrictAppendAssistantPart(b.parts, true, id)
}

func (b *xmStrictAssistantBuilder) info() xmStrictAssistantInfo {
	return xmStrictAssistantInfo{
		fingerprint: xmStrictReplyFingerprint(b.parts),
		parts:       b.parts,
		hasText:     b.firstText != "",
		hasTool:     b.hasTool,
		toolIDs:     b.toolIDs,
		firstText:   b.firstText,
		textLen:     b.textLen,
	}
}

// xmStrictReplyFingerprint 回复指纹。
func xmStrictReplyFingerprint(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	d := xxhash.New()
	_, _ = d.WriteString("xm-strict-reply-v1\x00")
	for _, p := range parts {
		xmStrictWritePart(d, p)
	}
	return strconv.FormatUint(d.Sum64(), 16)
}

func xmStrictWritePart(d *xxhash.Digest, part string) {
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(part)))
	_, _ = d.Write(lenBuf[:])
	if len(part) > xmStrictFirstBlockBytes {
		part = part[:xmStrictFirstBlockBytes]
	}
	_, _ = d.WriteString(part)
}

// xmStrictAppendAssistantPart 按规范化规则追加一个部分（文本去首尾空白、空文本跳过，最多 16 个）。
func xmStrictAppendAssistantPart(parts []string, isTool bool, value string) []string {
	if len(parts) >= xmStrictFirstMaxBlocks {
		return parts
	}
	if !isTool {
		value = strings.TrimSpace(value)
	}
	if value == "" {
		return parts
	}
	return append(parts, value)
}

// xmStrictAssistantFromRequest 请求历史里一条 assistant 消息的摘要。
func xmStrictAssistantFromRequest(msg gjson.Result) xmStrictAssistantInfo {
	content := msg.Get("content")
	var b xmStrictAssistantBuilder
	if content.Type == gjson.String {
		b.addText(content.String())
	} else {
		content.ForEach(func(_, block gjson.Result) bool {
			switch block.Get("type").Str {
			case "text":
				b.addText(block.Get("text").String())
			case "tool_use", "server_tool_use":
				b.addTool(block.Get("id").String())
			}
			return true
		})
	}
	return b.info()
}

// xmStrictExchange 在开场白状态上续算首轮问答（对话谱系）。没有任何部分时返回 ""。
func xmStrictExchange(state xxhash.Digest, parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	d := state
	_, _ = d.WriteString("\x00assistant-v3\x00")
	for _, p := range parts {
		xmStrictWritePart(&d, p)
	}
	return strconv.FormatUint(d.Sum64(), 16)
}

// xmStrictInspection 一次遍历请求 messages 的结果。
type xmStrictInspection struct {
	opening      string
	openingState xxhash.Digest
	// exchange 首轮问答；只有第一条 assistant 后面还有消息（真实历史轮次）时才计算。
	exchange string
	// sawAssistant 出现过 assistant 消息；endsWithAssistant 最后一条是 assistant（预填）。
	sawAssistant      bool
	endsWithAssistant bool
	// tip / prev 最后一条与倒数第二条 assistant。
	tip, prev *xmStrictAssistantInfo
	// lastUserText 最后一条 user 消息的文本（用于识别压缩请求），最多取前 4KB。
	lastUserText string
}

// xmStrictInspect 开场白 / 首轮问答 / 历史末尾一次算完。
//
// 开场白不含 model（对话中途切模型很常见）和 tools（MCP 重连、延迟加载工具都会让工具列表中途变化）；
// system 取前 1KB（动态内容一般在末尾）；第一条 user 取全部文本块（Claude Code 的第一块是
// CLAUDE.md / 日期 system-reminder，用户真正的问题在后面的块里），按原始 JSON 字符串取，
// string / 数组两种写法、cache_control 都不影响。
func xmStrictInspect(apiKeyID int64, userAgent string, systemRaw, messagesRaw []byte) xmStrictInspection {
	d := xxhash.New()
	var idBuf [8]byte
	binary.LittleEndian.PutUint64(idBuf[:], uint64(apiKeyID))
	_, _ = d.WriteString("xm-strict-fp-v2\x00")
	_, _ = d.Write(idBuf[:])
	_, _ = d.WriteString(xmUserAgentProduct(userAgent))
	_, _ = d.WriteString("\x00")

	budget := xmStrictSystemPrefixBytes
	writeSys := func(raw string) {
		if budget <= 0 {
			return
		}
		if len(raw) > budget {
			raw = raw[:budget]
		}
		_, _ = d.WriteString(raw)
		budget -= len(raw)
	}
	sys := gjson.Parse(xmBytesView(systemRaw))
	switch {
	case sys.Type == gjson.String:
		writeSys(sys.Raw)
	case sys.IsArray():
		sys.ForEach(func(_, block gjson.Result) bool {
			text := block.Get("text")
			if text.Type != gjson.String {
				return true
			}
			if strings.HasPrefix(strings.TrimSpace(text.Str), "x-anthropic-billing-header") {
				return true
			}
			writeSys(text.Raw)
			return budget > 0
		})
	}
	_, _ = d.WriteString("\x00")

	var res xmStrictInspection
	gotOpening := false
	var firstAssistant *xmStrictAssistantInfo
	firstAssistantFollowed := false
	var lastUser gjson.Result
	gjson.Parse(xmBytesView(messagesRaw)).ForEach(func(_, msg gjson.Result) bool {
		switch msg.Get("role").Str {
		case "user":
			if firstAssistant != nil {
				firstAssistantFollowed = true
			}
			res.endsWithAssistant = false
			lastUser = msg
			if gotOpening {
				return true
			}
			content := msg.Get("content")
			if content.Type == gjson.String {
				xmStrictWritePart(d, content.Raw)
			} else {
				n := 0
				content.ForEach(func(_, block gjson.Result) bool {
					if block.Get("type").Str == "text" {
						xmStrictWritePart(d, block.Get("text").Raw)
						n++
					}
					return n < xmStrictFirstMaxBlocks
				})
			}
			res.openingState, gotOpening = *d, true
		case "assistant":
			if !gotOpening {
				// assistant 出现在任何 user 之前：开场白为空。
				res.openingState, gotOpening = *d, true
			}
			if firstAssistant != nil {
				firstAssistantFollowed = true
			}
			info := xmStrictAssistantFromRequest(msg)
			res.sawAssistant, res.endsWithAssistant = true, true
			if firstAssistant == nil {
				firstAssistant = &info
			}
			res.prev, res.tip = res.tip, &info
		}
		return true
	})
	if !gotOpening {
		res.openingState = *d
	}
	res.opening = strconv.FormatUint(res.openingState.Sum64(), 16)
	if firstAssistant != nil && firstAssistantFollowed {
		res.exchange = xmStrictExchange(res.openingState, firstAssistant.parts)
	}
	if lastUser.Exists() {
		content := lastUser.Get("content")
		var b strings.Builder
		if content.Type == gjson.String {
			b.WriteString(content.String())
		} else {
			content.ForEach(func(_, block gjson.Result) bool {
				if block.Get("type").Str == "text" {
					b.WriteString(block.Get("text").String())
					b.WriteString("\n")
				}
				return b.Len() < 4096
			})
		}
		res.lastUserText = b.String()
	}
	return res
}

func xmUserAgentProduct(ua string) string {
	ua = strings.TrimSpace(ua)
	if i := strings.IndexAny(ua, "/ ("); i >= 0 {
		ua = ua[:i]
	}
	return strings.ToLower(ua)
}

// xmStrictFingerprint 开场白指纹。
func xmStrictFingerprint(apiKeyID int64, userAgent string, systemRaw, messagesRaw []byte) string {
	return xmStrictInspect(apiKeyID, userAgent, systemRaw, messagesRaw).opening
}

// ===== 历史末尾校验 =====

// XMStrictReplyPrefix 本网关最近生成的一条回复的明文前缀：第一个文本块（去首尾空白）的前 128 字节、
// 全部文本部分的总长度、以及工具调用 id（Anthropic 每次生成，外面伪造不出来）。
type XMStrictReplyPrefix struct {
	TextLen int
	ToolIDs []string
	Prefix  string
}

func xmStrictPrefixOf(info xmStrictAssistantInfo) XMStrictReplyPrefix {
	p := info.firstText
	if len(p) > xmStrictReplyPrefixBytes {
		p = p[:xmStrictReplyPrefixBytes]
	}
	return XMStrictReplyPrefix{TextLen: info.textLen, ToolIDs: info.toolIDs, Prefix: p}
}

// xmStrictPrefixMatches 一条被中断的回复（客户端手里的半截）与我们记录的某条回复是否吻合：
//   - 总文本长度不能超过记录的回复；
//   - 有文本时，第一个文本块 ≤128 字节必须是记录前缀的开头一截，>128 字节前 128 字节必须一致；
//   - 有工具调用时，所有工具调用 id 都必须在记录里（同一条回复里先完成的工具调用、之后被打断）。
func xmStrictPrefixMatches(info *xmStrictAssistantInfo, stored []XMStrictReplyPrefix) bool {
	if info == nil || (!info.hasText && !info.hasTool) {
		return false
	}
	t := info.firstText
	for _, p := range stored {
		if info.textLen > p.TextLen {
			continue
		}
		if info.hasTool && (len(info.toolIDs) == 0 || !xmStrictSubset(info.toolIDs, p.ToolIDs)) {
			continue
		}
		if info.hasText {
			if p.Prefix == "" {
				continue
			}
			if len(t) <= xmStrictReplyPrefixBytes {
				if !strings.HasPrefix(p.Prefix, t) {
					continue
				}
			} else if len(p.Prefix) != xmStrictReplyPrefixBytes || t[:xmStrictReplyPrefixBytes] != p.Prefix {
				continue
			}
		}
		return true
	}
	return false
}

func xmStrictSubset(ids, of []string) bool {
	for _, id := range ids {
		found := false
		for _, o := range of {
			if id == o {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// xmStrictVerifyTail 历史末尾是不是本网关生成的（宁可错杀）：
//  1. 最后一条 assistant 的完整指纹在回复记录里；
//  2. 最后一条有文本或工具调用，且与最近一条回复的前缀 / 工具调用 id 吻合（Esc 中断的半截回复）；
//  3. 最后一条既无文本也无工具调用（思考阶段就中断），则倒数第二条完整指纹命中，或与最近两条
//     回复之一吻合（连续两次中断）；没有倒数第二条（会话第一条回复就在思考阶段被打断）时只有
//     allowEmptyFirst（已绑定的会话）才放行——这时历史里没有任何 assistant 文本或工具调用。
//
// 外来的完整回复一定有文本或工具调用，过不了第 3 步的前提，所以不会"夹带一轮"。
// tipHit / prevHit 为两条完整指纹在回复记录里的命中情况；prefixes 为最近两条回复的前缀（新的在前）。
func xmStrictVerifyTail(tip, prev *xmStrictAssistantInfo, tipHit, prevHit bool, prefixes []XMStrictReplyPrefix, allowEmptyFirst bool) (bool, string) {
	if tip == nil {
		return false, "no_assistant"
	}
	if tipHit {
		return true, "tip"
	}
	if tip.hasText || tip.hasTool {
		if len(prefixes) > 0 && xmStrictPrefixMatches(tip, prefixes[:1]) {
			return true, "tip_prefix"
		}
		return false, "tip_not_ours"
	}
	if prev == nil {
		if allowEmptyFirst {
			return true, "tip_empty_first"
		}
		return false, "tip_empty_no_prev"
	}
	if prevHit {
		return true, "prev"
	}
	if xmStrictPrefixMatches(prev, prefixes) {
		return true, "prev_prefix"
	}
	return false, "prev_not_ours"
}

// XMRequestHasHistory 请求是否携带了历史交互：非末尾的 assistant 消息、带 tool_use / thinking 的
// assistant 消息、或 user 消息里的 tool_result。只有末尾一条纯文本 assistant（预填）不算历史。
// 只看结构，不看长度：Claude Code 新会话首个请求本身就很大。
func XMRequestHasHistory(messagesRaw []byte) bool {
	history := false
	trailingAssistant := false
	gjson.Parse(xmBytesView(messagesRaw)).ForEach(func(_, msg gjson.Result) bool {
		if trailingAssistant {
			// assistant 后面还有消息：这条 assistant 是真实轮次。
			history = true
			return false
		}
		content := msg.Get("content")
		switch msg.Get("role").Str {
		case "assistant":
			trailingAssistant = true
			content.ForEach(func(_, block gjson.Result) bool {
				switch block.Get("type").Str {
				case "tool_use", "server_tool_use", "thinking", "redacted_thinking":
					history = true
					return false
				}
				return true
			})
		case "user":
			content.ForEach(func(_, block gjson.Result) bool {
				if block.Get("type").Str == "tool_result" {
					history = true
					return false
				}
				return true
			})
		}
		return !history
	})
	return history
}
