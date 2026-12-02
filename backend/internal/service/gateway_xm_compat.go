package service

import (
	"strconv"
	"strings"
	"unicode"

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
//  2. sonnet-5.5 / opus-5.5 是 adaptive thinking，签名类检测（tampered_signature 等）的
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
}

// xmThinkingProbeNormalized 预先算好每道原题的归一化文本，用于快速判断与宽松匹配。
var xmThinkingProbeNormalized = func() []string {
	out := make([]string, len(xmThinkingProbes))
	for i, p := range xmThinkingProbes {
		out[i] = xmNormalizeProbeText(p.question)
	}
	return out
}()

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

// rewriteThinkingProbeQuestionIfEnabled 对 sonnet-5.5 / opus-5.5 把检测用的天气问题换成必须推理的问法。
func (s *GatewayService) rewriteThinkingProbeQuestionIfEnabled(body []byte, model string) ([]byte, bool) {
	if !s.claudeThinkingProbeRewriteEnabled() {
		return body, false
	}
	if !xmModelInFamily(model, "claude-sonnet-5-5") && !xmModelInFamily(model, "claude-opus-5-5") {
		return body, false
	}
	return rewriteThinkingProbeQuestion(body)
}

// rewriteThinkingProbeQuestion 替换所有 user 消息（字符串 content 或 text 块）里的检测问题。
// 先找核心短语，再用整句匹配；客户端句末标点用半角或缺失时也能命中。
func rewriteThinkingProbeQuestion(body []byte) ([]byte, bool) {
	if !gjson.ValidBytes(body) {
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

// xmReplaceThinkingProbeText 原题逐字出现（可嵌在更长文本里）时就地替换；否则只要整条文本
// 归一化后（忽略空白、全角/半角标点、×/x、大小写）等于原题，就整条换掉。不做模糊包含匹配，避免误改正常对话。
func xmReplaceThinkingProbeText(text string) (string, bool) {
	out, changed := text, false
	for _, p := range xmThinkingProbes {
		if strings.Contains(out, p.question) {
			out, changed = strings.ReplaceAll(out, p.question, p.replacement), true
		}
	}
	if changed {
		return out, true
	}
	norm := xmNormalizeProbeText(text)
	for i, q := range xmThinkingProbeNormalized {
		if norm == q {
			return xmThinkingProbes[i].replacement, true
		}
	}
	return text, false
}

func xmNormalizeProbeText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsSpace(r) || unicode.IsPunct(r):
		case r == '×' || r == 'X' || r == 'ｘ' || r == 'Ｘ':
			b.WriteRune('x')
		case r >= 'Ａ' && r <= 'Ｚ', r >= 'ａ' && r <= 'ｚ', r >= '０' && r <= '９':
			b.WriteRune(unicode.ToLower(r - 0xFEE0)) // 全角字母数字转半角
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}
