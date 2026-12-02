//go:build unit

package service

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestXmExtraInjectedUsageDeduct(t *testing.T) {
	for _, m := range []string{"claude-opus-5", "Claude-Opus-5", "claude-opus-5-20261101", "anthropic/claude-opus-5", "us.anthropic.claude-opus-5-v1"} {
		require.Equal(t, 2, xmExtraInjectedUsageDeduct(m), m)
	}
	for _, m := range []string{"claude-opus-5-5", "claude-opus-5-5-high", "claude-opus-5.5", "claude-sonnet-5-5", "claude-opus-4-5", "claude-sonnet-4-6", ""} {
		require.Equal(t, 0, xmExtraInjectedUsageDeduct(m), m)
	}
}

func TestRewriteThinkingProbeQuestion(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.ClaudeThinkingProbeRewrite = true
	s := &GatewayService{cfg: cfg}

	body := []byte(`{"model":"claude-sonnet-5-5","messages":[` +
		`{"role":"user","content":"请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"请帮我查一下北京今天的天气","signature":"x"}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"晴"},{"type":"text","text":"请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。"}]}]}`)

	out, ok := s.rewriteThinkingProbeQuestionIfEnabled(body, "claude-sonnet-5-5")
	require.True(t, ok)
	require.Equal(t, weatherProbe.replacement, gjson.GetBytes(out, "messages.0.content").String())
	require.Equal(t, weatherProbe.replacement, gjson.GetBytes(out, "messages.2.content.1.text").String())
	// assistant 内容（含 thinking）不动
	require.Equal(t, "请帮我查一下北京今天的天气", gjson.GetBytes(out, "messages.1.content.0.thinking").String())
	require.Equal(t, "晴", gjson.GetBytes(out, "messages.2.content.0.content").String())

	_, ok = s.rewriteThinkingProbeQuestionIfEnabled(body, "claude-opus-5-5-high")
	require.True(t, ok)

	// sonnet / opus / fable 全系列都改，haiku / mythos / 非 Claude 不改
	for _, m := range []string{
		"claude-opus-5", "claude-opus-4-8", "claude-opus-4-1-20250805", "claude-sonnet-4-6", "claude-sonnet-5",
		"claude-sonnet-5.5", "claude-fable-5-2", "claude-fable-5", "claude-3-5-sonnet-20241022", "claude-3-opus-20240229",
		"anthropic/claude-opus-5-5", "us.anthropic.claude-sonnet-4-6-v1:0", "Claude-Fable-5-2",
	} {
		_, ok = s.rewriteThinkingProbeQuestionIfEnabled(body, m)
		require.True(t, ok, m)
	}
	for _, m := range []string{"claude-haiku-5-5", "claude-3-5-haiku-20241022", "claude-mythos-5-2", "gpt-5-opus", "sonnet", ""} {
		_, ok = s.rewriteThinkingProbeQuestionIfEnabled(body, m)
		require.False(t, ok, m)
	}
	// 开关关闭、无关文本不改
	cfg.Gateway.ClaudeThinkingProbeRewrite = false
	_, ok = s.rewriteThinkingProbeQuestionIfEnabled(body, "claude-sonnet-5-5")
	require.False(t, ok)
	cfg.Gateway.ClaudeThinkingProbeRewrite = true

	// Python json.dumps 默认 ensure_ascii，中文是 \u 转义
	escaped := []byte(`{"messages":[{"role":"user","content":` + strconv.QuoteToASCII(weatherProbe.question) + `}]}`)
	require.Contains(t, string(escaped), `\u`)
	out, ok = s.rewriteThinkingProbeQuestionIfEnabled(escaped, "claude-opus-5-5")
	require.True(t, ok)
	require.Equal(t, weatherProbe.replacement, gjson.GetBytes(out, "messages.0.content").String())

	other := []byte(`{"messages":[{"role":"user","content":"请帮我查一下北京今天的天气和明天的空气质量"}]}`)
	_, ok = s.rewriteThinkingProbeQuestionIfEnabled(other, "claude-sonnet-5-5")
	require.False(t, ok)
}

func TestXmReplaceThinkingProbeTextExactOnly(t *testing.T) {
	// 嵌在更长文本里的原题替换，其余内容保留
	out, ok := xmReplaceThinkingProbeText("前言。" + weatherProbe.question)
	require.True(t, ok)
	require.Equal(t, "前言。"+weatherProbe.replacement, out)

	// 只做精确匹配：标点 / 空白 / 乘号不同都不改
	for _, in := range []string{
		"请帮我查一下北京今天的天气,好好思考后再决定用哪个工具.",
		"请帮我查一下北京今天的天气，好好思考后再决定用哪个工具",
		"经典棋盘覆盖问题：8×8 棋盘去掉左上角和右下角，能否用31张多米诺骨牌覆盖？请严格证明。",
		"8x8 棋盘去掉左上角和右下角，能否用31张多米诺骨牌覆盖？请用中文简单解释一下为什么。",
	} {
		_, ok := xmReplaceThinkingProbeText(in)
		require.False(t, ok, in)
	}
}

var (
	weatherProbe = xmThinkingProbes[0]
	dominoProbe  = xmThinkingProbes[1]
	skyProbe     = xmThinkingProbes[2]
)

func TestXmReplaceThinkingProbeTextSky(t *testing.T) {
	require.Equal(t, "请深入思考后回答：为什么天空是蓝色的？", skyProbe.question)
	require.Equal(t, "请深入思考后回答：为什么天空是蓝色的？去掉氧气颜色是否会变化?", skyProbe.replacement)

	out, ok := xmReplaceThinkingProbeText(skyProbe.question)
	require.True(t, ok)
	require.Equal(t, skyProbe.replacement, out)

	// 已经是替换后的形式：不重复追加
	out, ok = xmReplaceThinkingProbeText(skyProbe.replacement)
	require.False(t, ok)
	require.Equal(t, skyProbe.replacement, out)

	// 混合：一处已替换、一处原题，只换原题那处
	out, ok = xmReplaceThinkingProbeText(skyProbe.replacement + "\n" + skyProbe.question + "补充")
	require.True(t, ok)
	require.Equal(t, skyProbe.replacement+"\n"+skyProbe.replacement+"补充", out)

	// 半角问号等变体不命中
	_, ok = xmReplaceThinkingProbeText("请深入思考后回答：为什么天空是蓝色的?")
	require.False(t, ok)

	body := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":` + strconv.QuoteToASCII(skyProbe.question) + `}]}`)
	cfg := &config.Config{}
	cfg.Gateway.ClaudeThinkingProbeRewrite = true
	got, ok := (&GatewayService{cfg: cfg}).rewriteThinkingProbeQuestionIfEnabled(body, "claude-opus-5-5")
	require.True(t, ok)
	require.Equal(t, skyProbe.replacement, gjson.GetBytes(got, "messages.0.content").String())
}

func TestRewriteThinkingProbeQuestionDomino(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"` + dominoProbe.question + `"}]}]}`)
	out, ok := rewriteThinkingProbeQuestion(body)
	require.True(t, ok)
	require.Equal(t, dominoProbe.replacement, gjson.GetBytes(out, "messages.0.content.0.text").String())

	// Python ensure_ascii 转义：ASCII 原样、中文 \uXXXX 小写十六进制
	escaped := []byte(`{"messages":[{"role":"user","content":` + strconv.QuoteToASCII(dominoProbe.question) + `}]}`)
	require.Contains(t, string(escaped), `\u`)
	out, ok = rewriteThinkingProbeQuestion(escaped)
	require.True(t, ok)
	require.Equal(t, dominoProbe.replacement, gjson.GetBytes(out, "messages.0.content").String())
}

func TestXmBodyMayContainThinkingProbe(t *testing.T) {
	require.False(t, xmBodyMayContainThinkingProbe([]byte(`{"messages":[{"role":"user","content":"hello 北京天气"}]}`)))
	require.True(t, xmBodyMayContainThinkingProbe([]byte(`{"messages":[{"role":"user","content":"`+weatherProbe.question+`"}]}`)))
}

func BenchmarkRewriteThinkingProbeQuestionMiss(b *testing.B) {
	for name, text := range map[string]string{
		"zh":         strings.Repeat("一段很长的普通对话内容，帮忙整理一下资料。", 20000),
		"en":         strings.Repeat("A long ordinary conversation, please look it up. ", 20000),
		"zh-escaped": strings.Trim(strconv.QuoteToASCII(strings.Repeat("一段很长的普通对话内容，帮忙整理一下资料。", 20000)), `"`),
	} {
		body := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"` + text + `"}]}`)
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				rewriteThinkingProbeQuestion(body)
			}
		})
	}
}
