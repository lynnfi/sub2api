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
	"unicode/utf16"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	gocache "github.com/patrickmn/go-cache"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// gateway.claude_oauth_usage_deduct_injection：Claude OAuth 伪装路径仍照常注入
// （system 块、客户端 system 挪进 messages、工具改名），发给 Anthropic 的内容不变；
// 只在返回给客户端的 usage 里扣掉注入带来的 input token，使客户端看到的数字与
// 直接调用官方 API 一致。sub2api 内部计费 / 使用记录仍按上游真实 usage。
//
// 注入量 = count_tokens(伪装后的最小请求体) - count_tokens(客户端原始最小请求体)。
// 两个最小请求体只保留会被改写的部分（system / tools / tool_choice / 挪进来的
// 指令消息对）加同一条首句，结果按内容哈希缓存。
// x-anthropic-billing-header 块不算进 messages 的 input_tokens（count_tokens 却会
// 把它当文本计数，sonnet-4-6 约 30、opus-5-5 约 38 token；2026-12-01 在 188 实测），
// 所以伪装侧的最小请求体要去掉计费头块。

const (
	injectedUsageDeductionKey   = "claude_oauth_injected_usage_deduction"
	injectedUsageCountTimeout   = 15 * time.Second
	injectedUsageWaitTimeout    = 15 * time.Second
	injectedUsageProbeTextUnits = 32
)

var injectedUsageCountCache = gocache.New(6*time.Hour, 30*time.Minute)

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
	upMin, clMin, err := buildInjectedUsageCountBodies(clientBody, upstreamBody, model)
	if err != nil {
		logger.LegacyPrintf("service.gateway", "[UsageDeduct] skip: %v", err)
		return
	}
	d := &injectedUsageDeduction{done: make(chan struct{}), fold: !bytes.Contains(clientBody, []byte(`"cache_control"`))}
	c.Set(injectedUsageDeductionKey, d)
	countCtx := c.Copy()
	go func() {
		defer close(d.done)
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), injectedUsageCountTimeout)
		defer cancel()
		count := func(body []byte) (int, error) {
			return s.countInjectedUsageTokens(cctx, countCtx, account, body, model, token, tokenType, proxyURL, tlsProfile)
		}
		up, err := count(upMin)
		if err != nil {
			logger.LegacyPrintf("service.gateway", "[UsageDeduct] account=%d count upstream body failed: %v", account.ID, err)
			return
		}
		cl, err := count(clMin)
		if err != nil {
			logger.LegacyPrintf("service.gateway", "[UsageDeduct] account=%d count client body failed: %v", account.ID, err)
			return
		}
		d.delta, d.ok = up-cl+xmExtraInjectedUsageDeduct(model), true
	}()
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
	probe := injectedUsageProbeText(extractFirstUserText(upstreamBody))
	if injected > 0 {
		// 指令消息对在最前面，计费头指纹取自它；首句用客户端自己的首条文本即可。
		probe = injectedUsageProbeText(extractFirstUserText(clientBody))
	}
	probeMsg, _ := json.Marshal(map[string]any{"role": "user", "content": probe})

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

// injectedUsageProbeText 取首句前缀（≥ 计费指纹用到的前 21 个 UTF-16 单元），为空时用 "."。
func injectedUsageProbeText(first string) string {
	units := 0
	for i, r := range first {
		units += len(utf16.Encode([]rune{r}))
		if units >= injectedUsageProbeTextUnits {
			return first[:i+len(string(r))]
		}
	}
	if first == "" {
		return "."
	}
	return first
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
