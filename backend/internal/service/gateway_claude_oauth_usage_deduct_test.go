//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// usageDeductUpstream：count_tokens 返回 len(body)，/v1/messages 返回固定 usage。
type usageDeductUpstream struct {
	mu          sync.Mutex
	countBodies [][]byte
	msgBody     []byte
	stream      bool
	usage       string
}

func (u *usageDeductUpstream) Do(req *http.Request, proxyURL string, accountID int64, c int) (*http.Response, error) {
	return u.DoWithTLS(req, proxyURL, accountID, c, nil)
}

func (u *usageDeductUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	u.mu.Lock()
	defer u.mu.Unlock()
	if strings.Contains(req.URL.Path, "count_tokens") {
		u.countBodies = append(u.countBodies, body)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"input_tokens":%d}`, len(body))))}, nil
	}
	u.msgBody = body
	if u.stream {
		sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":" + u.usage + "}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":" + strings.Replace(u.usage, `"output_tokens":1`, `"output_tokens":2`, 1) + "}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6",` +
			`"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":` + u.usage + `}`))}, nil
}

// expectedDelta 按 count_tokens 请求体区分伪装体（带 Claude Code 身份块）与客户端体，返回两者之差。
func (u *usageDeductUpstream) expectedDelta(t *testing.T) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	require.Len(t, u.countBodies, 2)
	up, cl := -1, -1
	for _, b := range u.countBodies {
		require.NotContains(t, string(b), "x-anthropic-billing-header", "计费头不计入 messages input_tokens，算注入量时要去掉")
		if bytes.Contains(b, []byte("You are Claude Code")) {
			up = len(b)
		} else {
			cl = len(b)
		}
	}
	require.Positive(t, up)
	require.Positive(t, cl)
	return up - cl
}

func newUsageDeductService(upstream HTTPUpstream, enabled bool) *GatewayService {
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize, ClaudeOAuthUsageDeductInjection: enabled}}
	return &GatewayService{
		cfg:                  cfg,
		responseHeaderFilter: compileResponseHeaderFilter(cfg),
		httpUpstream:         upstream,
		rateLimitService:     &RateLimitService{},
		deferredService:      &DeferredService{},
	}
}

const usageDeductClientBody = `{"model":"claude-sonnet-4-6","max_tokens":64,"stream":%s,` +
	`"system":"Be terse.",` +
	`"tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}],` +
	`"messages":[{"role":"user","content":"What is the weather in Paris today?"}]}`

func runUsageDeductForward(t *testing.T, enabled, stream bool, usage string) (*usageDeductUpstream, *httptest.ResponseRecorder, *ForwardResult) {
	t.Helper()
	injectedUsageCountCache.Flush()
	injectedUsageDeltaCache.Flush()
	gin.SetMode(gin.TestMode)
	upstream := &usageDeductUpstream{stream: stream, usage: usage}
	svc := newUsageDeductService(upstream, enabled)
	rec, result := usageDeductForwardOnce(t, svc, fmt.Sprintf(usageDeductClientBody, fmt.Sprint(stream)))
	return upstream, rec, result
}

func usageDeductForwardOnce(t *testing.T, svc *GatewayService, body string) (*httptest.ResponseRecorder, *ForwardResult) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	c.Request.Header.Set("User-Agent", "third-party-client/1.0")
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	result, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.NoError(t, err)
	return rec, result
}

// 同一形态的第二个请求（对话内容、system 内容都不同）直接用缓存的注入量，不再调 count_tokens；
// 缓存 24 小时过期。
func TestUsageDeductInjection_ReusesCachedDeltaFor24h(t *testing.T) {
	upstream, rec, _ := runUsageDeductForward(t, true, false, `{"input_tokens":100000,"output_tokens":1}`)
	delta := upstream.expectedDelta(t)
	require.Equal(t, int64(100000-delta), gjson.Get(rec.Body.String(), "usage.input_tokens").Int())

	items := injectedUsageDeltaCache.Items()
	require.Len(t, items, 1)
	for _, it := range items {
		left := time.Until(time.Unix(0, it.Expiration))
		require.Greater(t, left, 23*time.Hour)
		require.LessOrEqual(t, left, 24*time.Hour)
	}

	svc := newUsageDeductService(upstream, true)
	other := strings.NewReplacer("Be terse.", "Answer in French, keep it short.", "What is the weather in Paris today?", "And in Tokyo?").
		Replace(fmt.Sprintf(usageDeductClientBody, "false"))
	rec, _ = usageDeductForwardOnce(t, svc, other)
	require.Len(t, upstream.countBodies, 2, "同形态请求复用缓存，不再调 count_tokens")
	require.Equal(t, int64(100000-delta), gjson.Get(rec.Body.String(), "usage.input_tokens").Int())
}

func TestUsageDeductInjection_DefaultOffLeavesUsage(t *testing.T) {
	upstream, rec, result := runUsageDeductForward(t, false, false, `{"input_tokens":1000,"output_tokens":1}`)
	require.Empty(t, upstream.countBodies)
	require.Equal(t, int64(1000), gjson.Get(rec.Body.String(), "usage.input_tokens").Int())
	require.Equal(t, 1000, result.Usage.InputTokens)
}

func TestUsageDeductInjection_NonStreamDeductsClientVisibleOnly(t *testing.T) {
	upstream, rec, result := runUsageDeductForward(t, true, false, `{"input_tokens":100000,"output_tokens":1}`)
	delta := upstream.expectedDelta(t)
	require.Positive(t, delta)
	require.Equal(t, int64(100000-delta), gjson.Get(rec.Body.String(), "usage.input_tokens").Int())
	require.Equal(t, 100000, result.Usage.InputTokens, "内部计费保持上游真实值")
	require.Contains(t, string(upstream.msgBody), "x-anthropic-billing-header", "发给上游的请求仍然注入")
}

func TestUsageDeductInjection_StreamFoldsProxyCacheIntoInput(t *testing.T) {
	usage := `{"input_tokens":5,"cache_creation_input_tokens":90000,"cache_read_input_tokens":10000,` +
		`"cache_creation":{"ephemeral_5m_input_tokens":90000,"ephemeral_1h_input_tokens":0},"output_tokens":1}`
	upstream, rec, result := runUsageDeductForward(t, true, true, usage)
	delta := upstream.expectedDelta(t)

	var starts, deltas int
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		ev := gjson.Parse(strings.TrimPrefix(line, "data: "))
		var u gjson.Result
		switch ev.Get("type").String() {
		case "message_start":
			u, starts = ev.Get("message.usage"), starts+1
		case "message_delta":
			u, deltas = ev.Get("usage"), deltas+1
		default:
			continue
		}
		// 客户端没有 cache_control：网关断点带来的缓存用量并回 input，再扣注入量
		require.Equal(t, int64(100005-delta), u.Get("input_tokens").Int(), line)
		require.Zero(t, u.Get("cache_creation_input_tokens").Int())
		require.Zero(t, u.Get("cache_read_input_tokens").Int())
		require.Zero(t, u.Get("cache_creation.ephemeral_5m_input_tokens").Int())
	}
	require.Equal(t, 1, starts)
	require.Equal(t, 1, deltas)
	require.Equal(t, 5, result.Usage.InputTokens)
	require.Equal(t, 90000, result.Usage.CacheCreationInputTokens)
	require.Equal(t, 10000, result.Usage.CacheReadInputTokens)
}

func TestBuildInjectedUsageCountBodies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client string
	}{
		{"with_system", `{"model":"m","system":"Be terse.","messages":[{"role":"user","content":"Explain quantum entanglement in simple words please"}]}`},
		{"without_system", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"Explain quantum entanglement in simple words please"}]},{"role":"assistant","content":"ok"},{"role":"user","content":"more"}]}`},
		{"short_text", `{"model":"m","messages":[{"role":"user","content":"Hi"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := []byte(tc.client)
			up := rewriteSystemForNonClaudeCodeWithPromptBlocks(client, gjson.GetBytes(client, "system").Value(), "", "")
			upMin, clMin, err := buildInjectedUsageCountBodies(client, up, "claude-sonnet-4-6")
			require.NoError(t, err)

			require.Contains(t, gjson.GetBytes(up, "system").Raw, "x-anthropic-billing-header")
			require.NotContains(t, gjson.GetBytes(upMin, "system").Raw, "x-anthropic-billing-header")
			require.Len(t, gjson.GetBytes(upMin, "system").Array(), len(gjson.GetBytes(up, "system").Array())-1)

			upMsgs := gjson.GetBytes(upMin, "messages").Array()
			clMsgs := gjson.GetBytes(clMin, "messages").Array()
			require.Len(t, clMsgs, 1)
			require.Equal(t, clMsgs[0].Raw, upMsgs[len(upMsgs)-1].Raw, "两边首句相同，做差时抵消")
			if gjson.GetBytes(client, "system").Exists() {
				require.Len(t, upMsgs, 3)
				require.Equal(t, "Be terse.", gjson.GetBytes(clMin, "system").String())
			} else {
				require.Len(t, upMsgs, 1)
				require.False(t, gjson.GetBytes(clMin, "system").Exists())
			}
		})
	}
}

func TestDeductInjectedUsage(t *testing.T) {
	parse := func(s string) map[string]any {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(s), &m))
		return m
	}
	// 客户端自己带 cache_control：从 cache_read → cache_creation → input 依次扣
	u := parse(`{"input_tokens":30,"cache_creation_input_tokens":50,"cache_read_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":40,"ephemeral_1h_input_tokens":10}}`)
	require.True(t, deductInjectedUsage(u, 60, false))
	require.Equal(t, 30, usageInt(u, "input_tokens"))
	require.Equal(t, 10, usageInt(u, "cache_creation_input_tokens"))
	require.Zero(t, usageInt(u, "cache_read_input_tokens"))
	cc := u["cache_creation"].(map[string]any)
	require.Zero(t, usageInt(cc, "ephemeral_5m_input_tokens"))
	require.Equal(t, 10, usageInt(cc, "ephemeral_1h_input_tokens"))

	// 扣减不会出现负数
	u = parse(`{"input_tokens":10}`)
	deductInjectedUsage(u, 50, true)
	require.Zero(t, usageInt(u, "input_tokens"))

	// 没有 cache 字段时不凭空添加
	u = parse(`{"input_tokens":100,"output_tokens":3}`)
	deductInjectedUsage(u, 15, true)
	require.Equal(t, 85, usageInt(u, "input_tokens"))
	_, has := u["cache_read_input_tokens"]
	require.False(t, has)
}
