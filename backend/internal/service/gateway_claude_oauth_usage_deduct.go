package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	gocache "github.com/patrickmn/go-cache"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/sync/singleflight"
)

// gateway.claude_oauth_usage_deduct_injection：Claude OAuth 伪装路径仍照常注入
// （system 块、客户端 system 挪进 messages、工具改名），发给 Anthropic 的内容不变；
// 只在返回给客户端的 usage 里扣掉注入带来的 input token，使客户端看到的数字与
// 直接调用官方 API 一致。sub2api 内部计费 / 使用记录仍按上游真实 usage。
//
// 注入量 = count_tokens(伪装后的最小请求体) - count_tokens(客户端原始最小请求体)。
// 两个最小请求体只保留会被改写的部分（system / tools / tool_choice / 挪进来的
// 指令消息对）加同一条固定首句。注入量只取决于"模型 + 注入配置 + 请求形态"
// （injectedUsageDeltaKey），每个 key 测一次后缓存 24 小时，过期后下一个请求再测一次，
// 避免每个新对话都拿 OAuth 账号去调一次上游 count_tokens（真实 Claude Code 不会这样做），
// 同时能跟上上游分词器 / 注入内容的变化。常见形态只有"带 system / 不带 system"两种，
// 所以一般每个模型 24 小时内最多测两次。
// x-anthropic-billing-header 块不算进 messages 的 input_tokens（count_tokens 却会
// 把它当文本计数，sonnet-4-6 约 30、opus-5-5 约 38 token；2026-12-01 在 188 实测），
// 所以伪装侧的最小请求体要去掉计费头块。

const (
	injectedUsageDeductionKey = "claude_oauth_injected_usage_deduction"
	injectedUsageCountTimeout = 15 * time.Second
	injectedUsageWaitTimeout  = 15 * time.Second
	// injectedUsageCacheTTL 注入量（以及单次 count_tokens 结果）的缓存时长。
	injectedUsageCacheTTL = 24 * time.Hour
)

var injectedUsageCountCache = gocache.New(injectedUsageCacheTTL, 30*time.Minute)

// injectedUsageDeltaCache 按 injectedUsageDeltaKey 缓存的注入量，24 小时过期。
var (
	injectedUsageDeltaCache  = gocache.New(injectedUsageCacheTTL, 30*time.Minute)
	injectedUsageDeltaFlight singleflight.Group
)

type injectedUsageDeduction struct {
	done  chan struct{}
	delta int
	fold  bool
	ok    bool
}

func (d *injectedUsageDeduction) wait() (delta int, fold bool, ok bool) {
	if d == nil {
		return 0, false, false
	}
	select {
	case <-d.done:
		return d.delta, d.fold, d.ok
	case <-time.After(injectedUsageWaitTimeout):
		return 0, false, false
	}
}

func (s *GatewayService) claudeOAuthUsageDeductInjectionEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.ClaudeOAuthUsageDeductInjection
}

// captureClientBodyForInjectedUsage 在伪装改写前保存客户端原始请求体；开关关闭或
// 本次请求不会注入时返回 nil，后续步骤都变成 no-op。
func (s *GatewayService) captureClientBodyForInjectedUsage(account *Account, shouldMimicClaudeCode bool, body []byte) []byte {
	if !shouldMimicClaudeCode || !s.claudeOAuthUsageDeductInjectionEnabled() || s.claudeOAuthTransparentPassthroughEnabled() {
		return nil
	}
	if account == nil || account.Platform != PlatformAnthropic || !account.IsOAuth() {
		return nil
	}
	return bytes.Clone(body)
}

// startInjectedUsageDeduction 与主请求并行计算注入量，结果挂到 gin.Context 供响应阶段使用。
func (s *GatewayService) startInjectedUsageDeduction(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	clientBody, upstreamBody []byte,
	model, token, tokenType, proxyURL string,
	tlsProfile *tlsfingerprint.Profile,
) {
	if c == nil || len(clientBody) == 0 || len(upstreamBody) == 0 {
		return
	}
	key, err := injectedUsageDeltaKey(clientBody, upstreamBody, model)
	if err != nil {
		logger.LegacyPrintf("service.gateway", "[UsageDeduct] skip: %v", err)
		return
	}
	d := &injectedUsageDeduction{done: make(chan struct{}), fold: !bytes.Contains(clientBody, []byte(`"cache_control"`))}
	c.Set(injectedUsageDeductionKey, d)
	extra := xmExtraInjectedUsageDeduct(model)
	if v, ok := injectedUsageDeltaCache.Get(key); ok {
		d.delta, d.ok = v.(int)+extra, true
		close(d.done)
		return
	}
	upMin, clMin, err := buildInjectedUsageCountBodies(clientBody, upstreamBody, model)
	if err != nil {
		close(d.done)
		logger.LegacyPrintf("service.gateway", "[UsageDeduct] skip: %v", err)
		return
	}
	countCtx := c.Copy()
	go func() {
		defer close(d.done)
		v, err, _ := injectedUsageDeltaFlight.Do(key, func() (any, error) {
			if v, ok := injectedUsageDeltaCache.Get(key); ok {
				return v, nil
			}
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), injectedUsageCountTimeout)
			defer cancel()
			count := func(body []byte) (int, error) {
				return s.countInjectedUsageTokens(cctx, countCtx, account, body, model, token, tokenType, proxyURL, tlsProfile)
			}
			up, err := count(upMin)
			if err != nil {
				return nil, fmt.Errorf("count upstream body: %w", err)
			}
			cl, err := count(clMin)
			if err != nil {
				return nil, fmt.Errorf("count client body: %w", err)
			}
			injectedUsageDeltaCache.Set(key, up-cl, injectedUsageCacheTTL)
			logger.LegacyPrintf("service.gateway", "[UsageDeduct] model=%s injected delta=%d measured, cached %s (key %s)", model, up-cl, injectedUsageCacheTTL, key[:12])
			return up - cl, nil
		})
		if err != nil {
			logger.LegacyPrintf("service.gateway", "[UsageDeduct] account=%d %v", account.ID, err)
			return
		}
		d.delta, d.ok = v.(int)+extra, true
	}()
}

// injectedUsageDeltaKey 注入量的缓存 key：只由"模型 + 注入配置 + 请求形态"决定，与对话内容
// 无关，同一个 key 24 小时内只用 count_tokens 测一次（不再每个新对话调一次上游）。
//
//   - 注入的 system 块（去掉计费头：计费头不计入 input_tokens，且内容随首句变化）；
//   - 形态 none：客户端没有 system；moved：客户端 system 挪进固定外壳的指令消息对，
//     外壳是常数、客户端 system 文本两边都有，差值与其内容无关；dropped：客户端 system 以
//     Claude Code 开头被整体替换，差值取决于被替换的内容，所以把它的哈希也放进 key；
//   - 工具改名：客户端工具超过 5 个时按工具集动态改名，差值取决于改名前后的名字。
func injectedUsageDeltaKey(clientBody, upstreamBody []byte, model string) (string, error) {
	clientMsgs := gjson.GetBytes(clientBody, "messages").Array()
	upMsgs := gjson.GetBytes(upstreamBody, "messages").Array()
	injected := len(upMsgs) - len(clientMsgs)
	if injected < 0 || injected > len(upMsgs) {
		return "", fmt.Errorf("unexpected message count client=%d upstream=%d", len(clientMsgs), len(upMsgs))
	}
	sysOnly, err := stripBillingHeaderSystemBlocks([]byte(`{"system":` + nonEmptyRaw(gjson.GetBytes(upstreamBody, "system").Raw) + `}`))
	if err != nil {
		return "", err
	}

	h := sha256.New()
	write := func(parts ...string) {
		for _, p := range parts {
			_, _ = h.Write([]byte(p))
			_, _ = h.Write([]byte{0})
		}
	}
	write("v2", model, gjson.GetBytes(sysOnly, "system").Raw)
	clientSystem := gjson.GetBytes(clientBody, "system")
	switch {
	case injected > 0:
		write("moved")
	case clientSystem.Exists() && clientSystem.Type != gjson.Null && strings.TrimSpace(clientSystem.String()) != "" && clientSystem.Raw != "[]":
		write("dropped", clientSystem.Raw)
	default:
		write("none")
	}
	clientTools := injectedUsageToolNames(clientBody)
	upTools := injectedUsageToolNames(upstreamBody)
	if clientTools != upTools {
		write("tools", clientTools, upTools)
	}
	if tc := gjson.GetBytes(upstreamBody, "tool_choice"); tc.Exists() {
		write("tool_choice", gjson.GetBytes(clientBody, "tool_choice").Raw, tc.Raw)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func injectedUsageToolNames(body []byte) string {
	var names []string
	gjson.GetBytes(body, "tools").ForEach(func(_, t gjson.Result) bool {
		names = append(names, t.Get("name").String())
		return true
	})
	return strings.Join(names, "\x01")
}

func nonEmptyRaw(raw string) string {
	if raw == "" {
		return "null"
	}
	return raw
}

func (s *GatewayService) countInjectedUsageTokens(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	model, token, tokenType, proxyURL string,
	tlsProfile *tlsfingerprint.Profile,
) (int, error) {
	sum := sha256.Sum256(append([]byte(model+"\x00"), body...))
	key := hex.EncodeToString(sum[:])
	if v, ok := injectedUsageCountCache.Get(key); ok {
		return v.(int), nil
	}
	req, _, err := s.buildCountTokensRequest(ctx, c, account, body, token, tokenType, model, true)
	if err != nil {
		return 0, err
	}
	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, tlsProfile)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("count_tokens status %d: %s", resp.StatusCode, truncateForLog(raw, 200))
	}
	n := gjson.GetBytes(raw, "input_tokens")
	if !n.Exists() {
		return 0, fmt.Errorf("count_tokens response without input_tokens")
	}
	injectedUsageCountCache.SetDefault(key, int(n.Int()))
	return int(n.Int()), nil
}

// buildInjectedUsageCountBodies 构造伪装后 / 客户端原始两个最小请求体，二者只差注入内容。
func buildInjectedUsageCountBodies(clientBody, upstreamBody []byte, model string) (upMin, clMin []byte, err error) {
	clientMsgs := gjson.GetBytes(clientBody, "messages").Array()
	upMsgs := gjson.GetBytes(upstreamBody, "messages").Array()
	injected := len(upMsgs) - len(clientMsgs)
	if injected < 0 || injected > len(upMsgs) {
		return nil, nil, fmt.Errorf("unexpected message count client=%d upstream=%d", len(clientMsgs), len(upMsgs))
	}
	// 首句用固定的 "."：计费头已去掉，首句只是让两个请求体合法，两边相同、做差抵消；
	// 用固定值才能让同一 injectedUsageDeltaKey 的测量结果与对话内容无关。
	probeMsg, _ := json.Marshal(map[string]any{"role": "user", "content": "."})

	up := make([][]byte, 0, injected+1)
	for _, m := range upMsgs[:injected] {
		up = append(up, []byte(m.Raw))
	}
	up = append(up, probeMsg)

	if upMin, err = minimalCountBody(upstreamBody, model, buildJSONArrayRaw(up)); err != nil {
		return nil, nil, err
	}
	if upMin, err = stripBillingHeaderSystemBlocks(upMin); err != nil {
		return nil, nil, err
	}
	if clMin, err = minimalCountBody(clientBody, model, buildJSONArrayRaw([][]byte{probeMsg})); err != nil {
		return nil, nil, err
	}
	return upMin, clMin, nil
}

// stripBillingHeaderSystemBlocks 去掉 system 数组里的 x-anthropic-billing-header 文本块。
func stripBillingHeaderSystemBlocks(body []byte) ([]byte, error) {
	sys := gjson.GetBytes(body, "system")
	if !sys.IsArray() {
		return body, nil
	}
	kept := make([][]byte, 0, len(sys.Array()))
	for _, b := range sys.Array() {
		if strings.HasPrefix(b.Get("text").String(), "x-anthropic-billing-header") {
			continue
		}
		kept = append(kept, []byte(b.Raw))
	}
	if len(kept) == 0 {
		return sjson.DeleteBytes(body, "system")
	}
	return sjson.SetRawBytes(body, "system", buildJSONArrayRaw(kept))
}

func minimalCountBody(src []byte, model string, messages []byte) ([]byte, error) {
	out := []byte(`{}`)
	var err error
	if out, err = sjson.SetBytes(out, "model", model); err != nil {
		return nil, err
	}
	if sys := gjson.GetBytes(src, "system"); sys.Exists() && sys.Type != gjson.Null {
		if out, err = sjson.SetRawBytes(out, "system", []byte(sys.Raw)); err != nil {
			return nil, err
		}
	}
	if tools := gjson.GetBytes(src, "tools"); tools.IsArray() && len(tools.Array()) > 0 {
		if out, err = sjson.SetRawBytes(out, "tools", []byte(tools.Raw)); err != nil {
			return nil, err
		}
		if tc := gjson.GetBytes(src, "tool_choice"); tc.Exists() {
			if out, err = sjson.SetRawBytes(out, "tool_choice", []byte(tc.Raw)); err != nil {
				return nil, err
			}
		}
	}
	return sjson.SetRawBytes(out, "messages", messages)
}

// applyInjectedUsageDeductionToBody 改写非流式响应体里的 usage（仅影响客户端可见内容）。
func applyInjectedUsageDeductionToBody(c *gin.Context, body []byte) []byte {
	d := injectedUsageDeductionFromContext(c)
	if d == nil {
		return body
	}
	usage := gjson.GetBytes(body, "usage")
	if !usage.IsObject() {
		return body
	}
	var u map[string]any
	if err := json.Unmarshal([]byte(usage.Raw), &u); err != nil {
		return body
	}
	delta, fold, ok := d.wait()
	if !ok || !deductInjectedUsage(u, delta, fold) {
		return body
	}
	raw, err := json.Marshal(u)
	if err != nil {
		return body
	}
	if out, err := sjson.SetRawBytes(body, "usage", raw); err == nil {
		return out
	}
	return body
}

// applyInjectedUsageDeductionToSSEEvent 改写 message_start / message_delta 里的 usage。
func applyInjectedUsageDeductionToSSEEvent(c *gin.Context, eventType string, event map[string]any) bool {
	if eventType != "message_start" && eventType != "message_delta" {
		return false
	}
	d := injectedUsageDeductionFromContext(c)
	if d == nil {
		return false
	}
	var u map[string]any
	if eventType == "message_start" {
		msg, _ := event["message"].(map[string]any)
		u, _ = msg["usage"].(map[string]any)
	} else {
		u, _ = event["usage"].(map[string]any)
	}
	if u == nil {
		return false
	}
	if _, has := u["input_tokens"]; !has {
		return false
	}
	delta, fold, ok := d.wait()
	if !ok {
		return false
	}
	return deductInjectedUsage(u, delta, fold)
}

func injectedUsageDeductionFromContext(c *gin.Context) *injectedUsageDeduction {
	if c == nil {
		return nil
	}
	v, ok := c.Get(injectedUsageDeductionKey)
	if !ok {
		return nil
	}
	d, _ := v.(*injectedUsageDeduction)
	return d
}

// deductInjectedUsage 在 usage 对象上扣除注入量。fold=true（客户端没有任何 cache_control）
// 时先把网关断点产生的 cache 用量并回 input_tokens，与官方 API 对无缓存请求的口径一致；
// 否则依次从 cache_read、cache_creation、input 扣（注入的 system 位于缓存前缀内）。
func deductInjectedUsage(u map[string]any, delta int, fold bool) bool {
	in := usageInt(u, "input_tokens")
	cc := usageInt(u, "cache_creation_input_tokens")
	cr := usageInt(u, "cache_read_input_tokens")
	cc5, cc1h := 0, 0
	ccObj, _ := u["cache_creation"].(map[string]any)
	if ccObj != nil {
		cc5 = usageInt(ccObj, "ephemeral_5m_input_tokens")
		cc1h = usageInt(ccObj, "ephemeral_1h_input_tokens")
	}

	if fold {
		in, cc, cr, cc5, cc1h = in+cc+cr, 0, 0, 0, 0
		in = max(in-delta, 0)
	} else {
		rest := delta
		take := func(v *int) {
			n := min(*v, max(rest, 0))
			*v -= n
			rest -= n
		}
		take(&cr)
		before := cc
		take(&cc)
		if removed := before - cc; removed > 0 {
			n := min(cc5, removed)
			cc5 -= n
			cc1h = max(cc1h-(removed-n), 0)
		}
		take(&in)
		if rest < 0 { // 注入量为负（极少见）：补回 input
			in -= rest
		}
	}

	changed := false
	set := func(m map[string]any, k string, v int) {
		if _, has := m[k]; has || v != 0 {
			if usageInt(m, k) != v {
				changed = true
			}
			m[k] = v
		}
	}
	set(u, "input_tokens", in)
	set(u, "cache_creation_input_tokens", cc)
	set(u, "cache_read_input_tokens", cr)
	if ccObj != nil {
		set(ccObj, "ephemeral_5m_input_tokens", cc5)
		set(ccObj, "ephemeral_1h_input_tokens", cc1h)
	}
	return changed
}

func usageInt(m map[string]any, k string) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	}
	return 0
}
