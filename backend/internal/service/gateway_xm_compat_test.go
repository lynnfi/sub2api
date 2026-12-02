//go:build unit

package service

import (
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

	body :=[]byte(`{"model":"claude-sonnet-5-5","messages":[` +
		`{"role":"user","content":"请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"请帮我查一下北京今天的天气","signature":"x"}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"晴"},{"type":"text","text":"请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。"}]}]}`)

	out, ok := s.rewriteThinkingProbeQuestionIfEnabled(body, "claude-sonnet-5-5")
	require.True(t, ok)
	require.Equal(t, xmThinkingProbeReplacement, gjson.GetBytes(out, "messages.0.content").String())
	require.Equal(t, xmThinkingProbeReplacement, gjson.GetBytes(out, "messages.2.content.1.text").String())
	// assistant 内容（含 thinking）不动
	require.Equal(t, "请帮我查一下北京今天的天气", gjson.GetBytes(out, "messages.1.content.0.thinking").String())
	require.Equal(t, "晴", gjson.GetBytes(out, "messages.2.content.0.content").String())

	_, ok = s.rewriteThinkingProbeQuestionIfEnabled(body, "claude-opus-5-5-high")
	require.True(t, ok)

	// 非 5.5 模型、开关关闭、无关文本都不改
	_, ok = s.rewriteThinkingProbeQuestionIfEnabled(body, "claude-opus-5")
	require.False(t, ok)
	_, ok = s.rewriteThinkingProbeQuestionIfEnabled(body, "claude-sonnet-4-6")
	require.False(t, ok)
	cfg.Gateway.ClaudeThinkingProbeRewrite = false
	_, ok = s.rewriteThinkingProbeQuestionIfEnabled(body, "claude-sonnet-5-5")
	require.False(t, ok)
	cfg.Gateway.ClaudeThinkingProbeRewrite = true

	// Python json.dumps 默认 ensure_ascii，中文是 \u 转义
	escaped := []byte(`{"messages":[{"role":"user","content":"请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。"}]}`)
	out, ok = s.rewriteThinkingProbeQuestionIfEnabled(escaped, "claude-opus-5-5")
	require.True(t, ok)
	require.Equal(t, xmThinkingProbeReplacement, gjson.GetBytes(out, "messages.0.content").String())

	other := []byte(`{"messages":[{"role":"user","content":"请帮我查一下北京今天的天气和明天的空气质量"}]}`)
	_, ok = s.rewriteThinkingProbeQuestionIfEnabled(other, "claude-sonnet-5-5")
	require.False(t, ok)
}

func TestXmReplaceThinkingProbeTextPunctuationVariants(t *testing.T) {
	for _, in := range []string{
		"请帮我查一下北京今天的天气,好好思考后再决定用哪个工具.",
		"请帮我查一下北京今天的天气，好好思考后再决定用哪个工具",
		" 请帮我查一下北京今天的天气， 好好思考后再决定用哪个工具。\n",
	} {
		out, ok := xmReplaceThinkingProbeText(in)
		require.True(t, ok, in)
		require.Equal(t, xmThinkingProbeReplacement, out)
	}
	// 嵌在更长文本里的整句也替换，其余内容保留
	out, ok := xmReplaceThinkingProbeText("前言。请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。")
	require.True(t, ok)
	require.Equal(t, "前言。"+xmThinkingProbeReplacement, out)
}
