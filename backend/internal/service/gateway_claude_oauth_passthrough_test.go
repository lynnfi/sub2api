//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// gateway.claude_oauth_transparent_passthrough：OAuth 账号 + 非 Claude Code 客户端时
// 请求体原样转发（不注入系统提示词 / metadata / 默认字段 / 工具改名 / cache 断点），
// 请求头仍按 Claude Code 伪装。

const claudeOAuthPassthroughTestBody = `{"model":"claude-opus-5","max_tokens":64,` +
	`"system":"You are a terse assistant.",` +
	`"tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}],` +
	`"thinking":{"type":"adaptive"},` +
	`"messages":[{"role":"user","content":"What is the weather in Paris?"}]}`

func newClaudeOAuthPassthroughUpstream() *anthropicHTTPUpstreamRecorder {
	return &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"msg_test","type":"message","role":"assistant",` +
			`"model":"claude-opus-5","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":23,"output_tokens":1}}`)),
	}}
}

func newClaudeOAuthPassthroughContext(path string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(claudeOAuthPassthroughTestBody))
	c.Request.Header.Set("User-Agent", "third-party-client/1.0")
	return c
}

func TestClaudeOAuthTransparentPassthrough_DefaultOff(t *testing.T) {
	require.False(t, (&GatewayService{}).claudeOAuthTransparentPassthroughEnabled())
	svc := newForwardPartialUsageServiceForTest(newClaudeOAuthPassthroughUpstream())
	require.False(t, svc.claudeOAuthTransparentPassthroughEnabled())
}

func TestClaudeOAuthTransparentPassthrough_ApplyMimicryReturnsOriginalBody(t *testing.T) {
	account := newAnthropicOAuthAccountForPartialUsageTest()
	body := []byte(claudeOAuthPassthroughTestBody)

	svc := newForwardPartialUsageServiceForTest(nil)
	mimicked := svc.applyClaudeCodeOAuthMimicryToBody(context.Background(), nil, account, body, "You are a terse assistant.", "claude-opus-5")
	require.NotEqual(t, string(body), string(mimicked), "开关关闭时仍应走伪装")

	svc.cfg.Gateway.ClaudeOAuthTransparentPassthrough = true
	out := svc.applyClaudeCodeOAuthMimicryToBody(context.Background(), nil, account, body, "You are a terse assistant.", "claude-opus-5")
	require.Equal(t, string(body), string(out))
}

func TestClaudeOAuthTransparentPassthrough_ForwardKeepsBodyAndMimicsHeaders(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "off"
		if enabled {
			name = "on"
		}
		t.Run(name, func(t *testing.T) {
			upstream := newClaudeOAuthPassthroughUpstream()
			svc := newForwardPartialUsageServiceForTest(upstream)
			svc.cfg.Gateway.ClaudeOAuthTransparentPassthrough = enabled

			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(claudeOAuthPassthroughTestBody)), PlatformAnthropic)
			require.NoError(t, err)
			_, err = svc.Forward(context.Background(), newClaudeOAuthPassthroughContext("/v1/messages"), newAnthropicOAuthAccountForPartialUsageTest(), parsed)
			require.NoError(t, err)
			require.NotNil(t, upstream.lastReq)

			// 请求头始终按 Claude Code 伪装
			require.True(t, strings.HasPrefix(getHeaderRaw(upstream.lastReq.Header, "user-agent"), "claude-cli/"))
			require.True(t, anthropicBetaTokensContains(getHeaderRaw(upstream.lastReq.Header, "anthropic-beta"), "oauth-2025-04-20"))

			if !enabled {
				require.Contains(t, string(upstream.lastBody), "x-anthropic-billing-header")
				return
			}
			require.JSONEq(t, claudeOAuthPassthroughTestBody, string(upstream.lastBody))
			require.Equal(t, "You are a terse assistant.", gjson.GetBytes(upstream.lastBody, "system").String())
			require.Equal(t, "get_weather", gjson.GetBytes(upstream.lastBody, "tools.0.name").String())
			for _, field := range []string{"metadata", "temperature", "context_management", "tools.0.cache_control"} {
				require.False(t, gjson.GetBytes(upstream.lastBody, field).Exists(), field)
			}
		})
	}
}

func TestClaudeOAuthTransparentPassthrough_CountTokensKeepsBody(t *testing.T) {
	upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"input_tokens":23}`)),
	}}
	svc := newForwardPartialUsageServiceForTest(upstream)
	svc.cfg.Gateway.ClaudeOAuthTransparentPassthrough = true

	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(claudeOAuthPassthroughTestBody)), PlatformAnthropic)
	require.NoError(t, err)
	err = svc.ForwardCountTokens(context.Background(), newClaudeOAuthPassthroughContext("/v1/messages/count_tokens"), newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)
	// count_tokens 端点只收输入字段，官方的 sanitizeCountTokensRequestBody 会删 max_tokens 等生成参数（与伪装无关）。
	want := sanitizeCountTokensRequestBody([]byte(claudeOAuthPassthroughTestBody))
	require.JSONEq(t, string(want), string(upstream.lastBody))
	require.Equal(t, "get_weather", gjson.GetBytes(upstream.lastBody, "tools.0.name").String())
	require.False(t, gjson.GetBytes(upstream.lastBody, "tools.0.cache_control").Exists())
}
