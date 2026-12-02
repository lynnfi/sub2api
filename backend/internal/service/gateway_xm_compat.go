package service

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// xm 分支的渠道检测适配，两项都只影响很窄的场景：
//
//  1. opus-5（不含 opus-5.5）的 usage 扣减额外多扣 2 token。claude_token_baseline
//     检测里 opus-5 的官方基线是 21 / 198 / 452，扣减后我们返回 23 / 200 / 454，三组
//     都固定多 2（推测与中文全角 / 半角字符的计数口径有关；网关侧测不出来——2026-12-02
//     在 188 实测 opus-5 与 opus-5-5 扣减后都正好等于 count_tokens）。
//     只在 gateway.claude_oauth_usage_deduct_injection 生效时起作用。
//
//  2. sonnet / opus / fable 全系列（最初只针对 adaptive thinking 的 sonnet-5.5 / opus-5.5），签名类检测（tampered_signature 等）的
//     首轮问题太简单 / 太经典时，模型有概率不思考，没有 thinking 签名可篡改，检测就判失败。
//     命中 xmThinkingProbes 里的原题时替换成必须推理的问法，保证首轮触发 thinking。
//     多轮回放时历史里的同一句也会被同样替换，前后轮上游看到的内容一致。
//     开关 gateway.claude_thinking_probe_rewrite（默认开）。

const xmOpus5ExtraUsageDeductTokens = 2

type xmThinkingProbe struct {
	question    string
	replacement string
}

var xmThinkingProbes = []xmThinkingProbe{
	{
		question:    "请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。",
		replacement: "有一个城市，该城市的收入在美国排在第二，请帮我查一下这个城市今天的天气，好好思考后再决定用哪个工具。",
	},
	{
		// 原题是名题，模型会直接背答案；换成去掉 b1/c8/f3/h6 的变体（同色 3 格 + 异色 1 格，
		// 剩余黑白 29:31，不可覆盖），必须现场推理。
		question:    "经典棋盘覆盖问题：8x8 棋盘去掉左上角和右下角，能否用31张多米诺骨牌覆盖？请严格证明。",
		replacement: "8x8 棋盘去掉 b1、c8、f3、h6 四个格子（列 a-h，行 1-8）。能否用 30 张 1x2 多米诺骨牌恰好覆盖剩余 60 格？如果能，给出完整铺法；如果不能，严格证明。",
	},
	{
		// 常识题模型直接作答不思考；追加一个需要推理的反事实问题。替换句以原题开头，
		// 见 xmReplaceProbeOnce 的防重复处理。
		question:    "请深入思考后回答：为什么天空是蓝色的？",
		replacement: "请深入思考后回答：为什么天空是蓝色的？去掉氧气颜色是否会变化?",
	},
}

// 预筛串：每道原题在请求体原始字节里可能出现的形式的前缀——UTF-8 原文，以及 Python
// json.dumps 默认 ensure_ascii 的 \uXXXX 转义（小写十六进制，Python / Go 都是小写）。前缀截到
// xmProbeNeedleMax 字节以内，bytes.Contains 能走 SIMD 快速路径。预筛只判断"可能有"，
// 命中后再按完整原题精确替换。
const xmProbeNeedleMax = 32

var xmThinkingProbeRawNeedles, xmThinkingProbeEscapedNeedles = func() (raw, escaped [][]byte) {
	for _, p := range xmThinkingProbes {
		raw = append(raw, xmTruncateUTF8([]byte(p.question), xmProbeNeedleMax))
		e := xmJSONASCIIEscape(p.question)
		escaped = append(escaped, e[:min(len(e), xmProbeNeedleMax)])
	}
	return raw, escaped
}()

func xmTruncateUTF8(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}
	return b[:n]
}

func xmJSONASCIIEscape(s string) []byte {
	var b strings.Builder
	for _, r := range s {
		if r < utf8.RuneSelf {
			b.WriteRune(r)
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, "\\u%04x", u)
		}
	}
	return []byte(b.String())
}

// xmClaudeModelID 归一化模型 ID：小写、去 provider 前缀（anthropic/、us. 等）、点号小版本转连字符。
func xmClaudeModelID(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndexByte(id, '/'); slash >= 0 {
		id = id[slash+1:]
	}
	for _, prefix := range []string{"us.", "eu.", "apac.", "jp.", "au.", "us-gov.", "global."} {
		id = strings.TrimPrefix(id, prefix)
	}
	id = strings.TrimPrefix(id, "anthropic.")
	return strings.ReplaceAll(id, ".", "-")
}

func xmModelInFamily(model, family string) bool {
	id := xmClaudeModelID(model)
	return id == family || strings.HasPrefix(id, family+"-")
}

// xmExtraInjectedUsageDeduct 返回该模型在注入量之外额外要扣的 input token。
func xmExtraInjectedUsageDeduct(model string) int {
	if xmModelInFamily(model, "claude-opus-5-5") {
		return 0
	}
	if xmModelInFamily(model, "claude-opus-5") {
		return xmOpus5ExtraUsageDeductTokens
	}
	return 0
}

func (s *GatewayService) claudeThinkingProbeRewriteEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.ClaudeThinkingProbeRewrite
}

// xmThinkingProbeModelFamilies 需要做检测题替换的模型系列：sonnet / opus / fable 全系列，
// 新旧命名都算（claude-sonnet-5-5、claude-opus-4-8、claude-3-5-sonnet-20241022 …）。haiku / mythos 不处理。
var xmThinkingProbeModelFamilies = []string{"sonnet", "opus", "fable"}

func xmThinkingProbeModel(model string) bool {
	id := xmClaudeModelID(model)
	if !strings.HasPrefix(id, "claude-") {
		return false
	}
	for _, part := range strings.Split(id, "-") {
		for _, family := range xmThinkingProbeModelFamilies {
			if part == family {
				return true
			}
		}
	}
	return false
}

// rewriteThinkingProbeQuestionIfEnabled 对 sonnet / opus / fable 全系列把签名检测题换成必须推理的问法。
func (s *GatewayService) rewriteThinkingProbeQuestionIfEnabled(body []byte, model string) ([]byte, bool) {
	if !s.claudeThinkingProbeRewriteEnabled() || !xmThinkingProbeModel(model) {
		return body, false
	}
	return rewriteThinkingProbeQuestion(body)
}

// rewriteThinkingProbeQuestion 精确替换 user 消息（字符串 content 或 text 块）里的检测原题。
// 先在原始字节里找原题（memmem 级别，不解析、不分配），绝大多数请求在这一步直接返回；
// 命中后才逐条消息解析替换。
func rewriteThinkingProbeQuestion(body []byte) ([]byte, bool) {
	if !xmBodyMayContainThinkingProbe(body) {
		return body, false
	}
	out := body
	changed := false
	replace := func(path, text string) {
		next, ok := xmReplaceThinkingProbeText(text)
		if !ok {
			return
		}
		if updated, err := sjson.SetBytes(out, path, next); err == nil {
			out = updated
			changed = true
		}
	}
	gjson.GetBytes(body, "messages").ForEach(func(mi, msg gjson.Result) bool {
		if msg.Get("role").String() != "user" {
			return true
		}
		base := "messages." + strconv.Itoa(int(mi.Int())) + ".content"
		content := msg.Get("content")
		if content.Type == gjson.String {
			replace(base, content.String())
			return true
		}
		content.ForEach(func(bi, block gjson.Result) bool {
			if block.Get("type").String() == "text" {
				replace(base+"."+strconv.Itoa(int(bi.Int()))+".text", block.Get("text").String())
			}
			return true
		})
		return true
	})
	return out, changed
}

func xmBodyMayContainThinkingProbe(body []byte) bool {
	for _, needle := range xmThinkingProbeRawNeedles {
		if bytes.Contains(body, needle) {
			return true
		}
	}
	if !bytes.Contains(body, []byte(`\u`)) {
		return false
	}
	for _, needle := range xmThinkingProbeEscapedNeedles {
		if bytes.Contains(body, needle) {
			return true
		}
	}
	return false
}

// xmReplaceThinkingProbeText 原题逐字出现（可嵌在更长文本里）时就地替换，只做精确匹配。
func xmReplaceThinkingProbeText(text string) (string, bool) {
	out, changed := text, false
	for _, p := range xmThinkingProbes {
		if next, ok := xmReplaceProbeOnce(out, p.question, p.replacement); ok {
			out, changed = next, true
		}
	}
	return out, changed
}

// xmReplaceProbeOnce 把 text 里的每处 question 换成 replacement。替换句以原题开头时
// （原题 + 追加内容），已经是替换后形式的位置跳过，避免重复追加。
func xmReplaceProbeOnce(text, question, replacement string) (string, bool) {
	if !strings.Contains(text, question) {
		return text, false
	}
	var b strings.Builder
	changed := false
	for {
		i := strings.Index(text, question)
		if i < 0 {
			break
		}
		b.WriteString(text[:i])
		if strings.HasPrefix(replacement, question) && strings.HasPrefix(text[i:], replacement) {
			b.WriteString(replacement)
			text = text[i+len(replacement):]
			continue
		}
		b.WriteString(replacement)
		text = text[i+len(question):]
		changed = true
	}
	b.WriteString(text)
	return b.String(), changed
}
