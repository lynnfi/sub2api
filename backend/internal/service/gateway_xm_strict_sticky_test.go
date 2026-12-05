//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ===== 种子指纹 =====

func xmStrictParse(t *testing.T, body string) *ParsedRequest {
	t.Helper()
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	return parsed
}

func xmStrictFP(t *testing.T, apiKeyID int64, ua, body string) string {
	t.Helper()
	p := xmStrictParse(t, body)
	return xmStrictFingerprint(apiKeyID, ua, p.SystemRaw(), p.MessagesRaw())
}

func TestXMStrictFingerprintStableAcrossTurns(t *testing.T) {
	longSys := "You are a helpful assistant. "
	for len(longSys) < 1500 {
		longSys += "Rules rules rules. "
	}
	turn1 := `{"model":"claude-sonnet-4-6","system":"` + longSys + `Today is 2026-12-04.",` +
		`"messages":[{"role":"user","content":"帮我写一个排序函数"}]}`
	base := xmStrictFP(t, 7, "CherryStudio/1.2.3 (Macintosh)", turn1)

	same := map[string]string{
		// 第 2 轮：system 换成数组 + cache_control + 计费头块，末尾日期变了（超出 1KB 前缀），
		// 第一条 user 变成数组 + cache_control，还多了一个图片块；切了模型；客户端升级。
		"later turn": `{"model":"claude-opus-4-6","system":[` +
			`{"type":"text","text":"x-anthropic-billing-header: cc_version=1; cch=abc;"},` +
			`{"type":"text","text":"` + longSys + `Today is 2026-12-05.","cache_control":{"type":"ephemeral"}}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"帮我写一个排序函数","cache_control":{"type":"ephemeral"}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},` +
			`{"role":"assistant","content":[{"type":"text","text":"好的"}]},` +
			`{"role":"user","content":"再加上注释"}]}`,
	}
	for name, body := range same {
		require.Equal(t, base, xmStrictFP(t, 7, "CherryStudio/1.3.0 (Windows)", body), name)
	}

	differ := map[string]struct {
		apiKeyID int64
		ua       string
		body     string
	}{
		"other api key":     {8, "CherryStudio/1.2.3", turn1},
		"other client":      {7, "opencode/0.5", turn1},
		"other first ask":   {7, "CherryStudio/1.2.3", `{"model":"m","system":"` + longSys + `","messages":[{"role":"user","content":"帮我写一个查找函数"}]}`},
		"other system head": {7, "CherryStudio/1.2.3", `{"model":"m","system":"Different head. ` + longSys + `","messages":[{"role":"user","content":"帮我写一个排序函数"}]}`},
	}
	for name, tc := range differ {
		require.NotEqual(t, base, xmStrictFP(t, tc.apiKeyID, tc.ua, tc.body), name)
	}
}

func TestXMStrictFingerprintLongFirstMessageUsesPrefixAndLength(t *testing.T) {
	big := make([]byte, 0, 20000)
	for len(big) < 20000 {
		big = append(big, "lorem ipsum "...)
	}
	a := xmStrictFP(t, 1, "x", `{"model":"m","messages":[{"role":"user","content":"`+string(big)+`"}]}`)
	b := xmStrictFP(t, 1, "x", `{"model":"m","messages":[{"role":"user","content":"`+string(big)+`tail"}]}`)
	require.NotEqual(t, a, b, "前缀相同但长度不同应区分")
}

func TestXMStrictSessionIDSources(t *testing.T) {
	sid := "0f9c8a52-1d7e-4a40-9f6b-2a1b3c4d5e6f"
	body := `{"model":"m","metadata":{"user_id":"user_` + fmt.Sprintf("%064x", 1) + `_account__session_` + sid + `"},"messages":[{"role":"user","content":"hi"}]}`
	require.Equal(t, sid, xmStrictSessionID(xmStrictParse(t, body), ""))

	plain := xmStrictParse(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, "hdr-session", xmStrictSessionID(plain, "hdr-session"))
	require.Empty(t, xmStrictSessionID(plain, ""))
}

// ===== 历史判断 =====

func TestXMRequestHasHistory(t *testing.T) {
	cases := map[string]struct {
		messages string
		want     bool
	}{
		"single user string":                {`[{"role":"user","content":"hi"}]`, false},
		"single user blocks":                {`[{"role":"user","content":[{"type":"text","text":"<system-reminder>ctx</system-reminder>"},{"type":"text","text":"hi"}]}]`, false},
		"user mentions tool_result in text": {`[{"role":"user","content":"what is a \"tool_result\" block?"}]`, false},
		"trailing text prefill":             {`[{"role":"user","content":"hi"},{"role":"assistant","content":"{"}]`, false},
		"assistant then user":               {`[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"more"}]`, true},
		"trailing tool_use":                 {`[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"x","input":{}}]}]`, true},
		"trailing thinking":                 {`[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"..","signature":"s"}]}]`, true},
		"tool_result in user":               {`[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]`, true},
		"empty":                             {`[]`, false},
	}
	for name, tc := range cases {
		require.Equal(t, tc.want, XMRequestHasHistory([]byte(tc.messages)), name)
	}
}

// ===== 开关 / 绑定值 / 限流头 =====

func TestXMStrictGroupsSwitch(t *testing.T) {
	cfg := testConfig()
	g3, g4 := int64(3), int64(4)
	require.False(t, xmStrictStickyEnabledForGroup(cfg, &g3))
	cfg.Gateway.ClaudeStrictStickyGroups = " 3, 5 "
	require.True(t, xmStrictStickyEnabledForGroup(cfg, &g3))
	require.False(t, xmStrictStickyEnabledForGroup(cfg, &g4))
	require.False(t, xmStrictStickyEnabledForGroup(cfg, nil))
	cfg.Gateway.ClaudeStrictStickyGroups = "*"
	require.True(t, xmStrictStickyEnabledForGroup(cfg, &g4))
	require.True(t, xmStrictStickyEnabledForGroup(cfg, nil))
	for _, off := range []string{"off", "OFF", "none", "false", "disabled"} {
		cfg.Gateway.ClaudeStrictStickyGroups = off
		require.False(t, xmStrictStickyEnabledForGroup(cfg, &g3), off)
	}
}

func TestParseXMStrictValue(t *testing.T) {
	id, confirmed := parseXMStrictValue("c:42")
	require.Equal(t, int64(42), id)
	require.True(t, confirmed)
	id, confirmed = parseXMStrictValue("p:7")
	require.Equal(t, int64(7), id)
	require.False(t, confirmed)
	id, _ = parseXMStrictValue("")
	require.Zero(t, id)
	id, _ = parseXMStrictValue("x:1")
	require.Zero(t, id)
}

func TestXMUpstreamRateLimitWait(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := http.Header{}
	h.Set("Retry-After", "30")
	require.Equal(t, 30*time.Second, xmUpstreamRateLimitWait(h, now))

	h = http.Header{}
	h.Set("anthropic-ratelimit-unified-status", "rejected")
	h.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(now.Add(3*time.Hour).Unix(), 10))
	h.Set("anthropic-ratelimit-unified-7d-status", "allowed")
	h.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(now.Add(100*time.Hour).Unix(), 10))
	require.Equal(t, 3*time.Hour, xmUpstreamRateLimitWait(h, now), "没被拒的 7d 窗口不算")

	fe := &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, ResponseHeaders: http.Header{"Retry-After": {"10"}}}
	require.Nil(t, XMStrictClassifyUpstreamFailover(1, fe), "短期 429 原样透传")
	fe = &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, ResponseHeaders: http.Header{"Retry-After": {"3600"}}}
	require.NotNil(t, XMStrictClassifyUpstreamFailover(1, fe))
	require.NotNil(t, XMStrictClassifyUpstreamFailover(1, &UpstreamFailoverError{StatusCode: http.StatusUnauthorized}))
	require.Nil(t, XMStrictClassifyUpstreamFailover(1, &UpstreamFailoverError{StatusCode: 529}))
}

// ===== 选号流程 =====

type xmStrictCacheMock struct {
	mockGatewayCacheForPlatform
	m        map[string]string
	replies  map[string][]string
	prefixes map[string][]XMStrictReplyPrefix
}

func (c *xmStrictCacheMock) k(groupID int64, key string) string {
	return fmt.Sprintf("%d:%s", groupID, key)
}

func (c *xmStrictCacheMock) XMStrictGetSession(_ context.Context, groupID int64, key string) (string, error) {
	return c.m[c.k(groupID, key)], nil
}

func (c *xmStrictCacheMock) XMStrictClaimSession(_ context.Context, groupID int64, key, value string, replaceable []string, _ time.Duration) (string, error) {
	cur, ok := c.m[c.k(groupID, key)]
	if !ok || cur == value {
		c.m[c.k(groupID, key)] = value
		return value, nil
	}
	for _, r := range replaceable {
		if cur == r {
			c.m[c.k(groupID, key)] = value
			return value, nil
		}
	}
	return cur, nil
}

func (c *xmStrictCacheMock) XMStrictConfirmSession(_ context.Context, groupID int64, key string, accountID int64, _ time.Duration) (bool, error) {
	cur, ok := c.m[c.k(groupID, key)]
	id := strconv.FormatInt(accountID, 10)
	if !ok || cur == "p:"+id || cur == "c:"+id {
		c.m[c.k(groupID, key)] = "c:" + id
		return true, nil
	}
	return false, nil
}

func (c *xmStrictCacheMock) XMStrictLookup(_ context.Context, groupID int64, key, lineage string, scopes []string, fps []string) (XMStrictLookupResult, error) {
	res := XMStrictLookupResult{Binding: c.m[c.k(groupID, key)]}
	if lineage != "" {
		res.Lineage = c.m[c.k(groupID, "fx:"+lineage)]
	}
	for _, scope := range scopes {
		var r XMStrictScopeResult
		for _, fp := range fps {
			hit := false
			for _, rec := range c.replies[c.k(groupID, scope)] {
				hit = hit || (fp != "" && rec == fp)
			}
			r.Hits = append(r.Hits, hit)
		}
		r.Prefixes = c.prefixes[c.k(groupID, scope)]
		res.Scopes = append(res.Scopes, r)
	}
	return res, nil
}

func (c *xmStrictCacheMock) XMStrictRecordReply(_ context.Context, groupID int64, rec XMStrictReplyRecord, _ time.Duration, keep int) error {
	for _, sc := range rec.Scopes {
		lk := c.k(groupID, sc.Scope)
		if rec.Fingerprint != "" {
			rs := append(c.replies[lk], rec.Fingerprint)
			if len(rs) > keep {
				rs = rs[len(rs)-keep:]
			}
			c.replies[lk] = rs
		}
		ps := c.prefixes[lk]
		if sc.ReplaceHead && len(ps) > 0 {
			ps = append([]XMStrictReplyPrefix{rec.Prefix}, ps[1:]...)
		} else {
			ps = append([]XMStrictReplyPrefix{rec.Prefix}, ps...)
		}
		if len(ps) > 2 {
			ps = ps[:2]
		}
		c.prefixes[lk] = ps
	}
	if rec.RegisterLineage && rec.Fingerprint != "" {
		c.m[c.k(groupID, "fx:"+rec.Lineage)] = "c:" + strconv.FormatInt(rec.AccountID, 10)
	}
	return nil
}

type xmStrictRepo struct {
	*mockAccountRepoForPlatform
}

func (r xmStrictRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	acc, err := r.mockAccountRepoForPlatform.GetByID(ctx, id)
	if err != nil {
		return nil, ErrAccountNotFound
	}
	return acc, nil
}

type xmStrictFixture struct {
	svc   *GatewayService
	cache *xmStrictCacheMock
	repo  *mockAccountRepoForPlatform
}

func newXMStrictFixture(accounts ...Account) *xmStrictFixture {
	repo := &mockAccountRepoForPlatform{accounts: accounts, accountsByID: map[int64]*Account{}}
	for i := range repo.accounts {
		repo.accountsByID[repo.accounts[i].ID] = &repo.accounts[i]
	}
	cache := &xmStrictCacheMock{m: map[string]string{}, replies: map[string][]string{}, prefixes: map[string][]XMStrictReplyPrefix{}}
	cfg := testConfig()
	cfg.Gateway.Scheduling.LoadBatchEnabled = false
	cfg.Gateway.ClaudeStrictStickyGroups = "*"
	return &xmStrictFixture{
		svc:   &GatewayService{accountRepo: xmStrictRepo{repo}, cache: cache, cfg: cfg},
		cache: cache,
		repo:  repo,
	}
}

func xmStrictAccounts() []Account {
	return []Account{
		{ID: 1, Platform: PlatformAnthropic, Priority: 1, Status: StatusActive, Schedulable: true, Concurrency: 5},
		{ID: 2, Platform: PlatformAnthropic, Priority: 2, Status: StatusActive, Schedulable: true, Concurrency: 5},
	}
}

const (
	xmStrictSID       = "11111111-2222-3333-4444-555555555555"
	xmStrictForkSID   = "99999999-8888-7777-6666-555555555555"
	xmStrictModelName = "claude-sonnet-4-6"
	xmStrictReplyA    = "Sure, I can help with that. Here is a detailed plan for refactoring the module."
)

var (
	xmStrictFresh   = xmStrictBody(xmStrictSID, `[{"role":"user","content":"hi"}]`)
	xmStrictFPFresh = xmStrictBody("", `[{"role":"user","content":"hi"}]`)
)

// xmStrictBody 构造请求体；sid 为空表示没有 session_id。
func xmStrictBody(sid, messages string) string {
	meta := ""
	if sid != "" {
		meta = `"metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"` + sid + `\"}"},`
	}
	return `{"model":"` + xmStrictModelName + `",` + meta + `"messages":` + messages + `}`
}

func xmStrictJSON(s string) string {
	b := strings.Builder{}
	b.WriteString(`"`)
	b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s))
	b.WriteString(`"`)
	return b.String()
}

// xmStrictHist 历史：hi → reply → 之后的消息。
func xmStrictHist(reply string, rest ...string) string {
	msgs := []string{`{"role":"user","content":"hi"}`, `{"role":"assistant","content":` + xmStrictJSON(reply) + `}`}
	if len(rest) == 0 {
		rest = []string{`{"role":"user","content":"more"}`}
	}
	return "[" + strings.Join(append(msgs, rest...), ",") + "]"
}

func (f *xmStrictFixture) begin(t *testing.T, body string) (context.Context, error) {
	t.Helper()
	ctx, _, err := f.beginCC(t, body, false)
	return ctx, err
}

func (f *xmStrictFixture) beginCC(t *testing.T, body string, claudeCode bool) (context.Context, []byte, error) {
	t.Helper()
	ctx := SetClaudeCodeClient(context.Background(), claudeCode)
	return f.svc.XMStrictStickyBegin(ctx, nil, 9, "ua/1", "", xmStrictParse(t, body))
}

func (f *xmStrictFixture) selectAccount(ctx context.Context, excluded map[int64]struct{}) (*AccountSelectionResult, error) {
	return f.svc.SelectAccountWithLoadAwareness(ctx, nil, "", xmStrictModelName, excluded, "", 0)
}

func xmStrictGin(ctx context.Context) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
	return c
}

func xmStrictTextReplyEvents(text string) []string {
	half := len(text) / 2
	return []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"想一想"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":` + xmStrictJSON(text[:half]) + `}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":` + xmStrictJSON(text[half:]) + `}}`,
		`{"type":"content_block_stop","index":1}`,
	}
}

// serveSSE 模拟上游流式回复经过网关：每个 SSE data 都过一遍截取钩子。
func (f *xmStrictFixture) serveSSE(ctx context.Context, accountID int64, events []string, complete bool) {
	c := xmStrictGin(ctx)
	acc := &Account{ID: accountID}
	all := append([]string{`{"type":"message_start","message":{"id":"msg_1","content":[]}}`}, events...)
	if complete {
		all = append(all, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`)
	}
	for _, ev := range all {
		f.svc.xmStrictObserveSSE(c, acc, ev)
	}
}

// serve 走完一个请求：入口、选号、上游回复、确认。返回服务它的账号。
func (f *xmStrictFixture) serve(t *testing.T, body, reply string) int64 {
	t.Helper()
	ctx, err := f.begin(t, body)
	require.NoError(t, err)
	res, err := f.selectAccount(ctx, nil)
	require.NoError(t, err)
	f.serveSSE(ctx, res.Account.ID, xmStrictTextReplyEvents(reply), true)
	f.svc.XMStrictStickyConfirm(ctx, res.Account.ID)
	return res.Account.ID
}

// establish 在账号 accountID 上建立会话 sid，第一条回复是 xmStrictReplyA。
func (f *xmStrictFixture) establish(t *testing.T, sid string, accountID int64) {
	t.Helper()
	f.cache.m["0:sid:"+sid] = "p:" + strconv.FormatInt(accountID, 10)
	require.Equal(t, accountID, f.serve(t, xmStrictBody(sid, `[{"role":"user","content":"hi"}]`), xmStrictReplyA))
	require.Equal(t, "c:"+strconv.FormatInt(accountID, 10), f.cache.m["0:sid:"+sid])
}

func (f *xmStrictFixture) requireReject(t *testing.T, body, reason string) {
	t.Helper()
	_, err := f.begin(t, body)
	var reject *XMStrictRejectError
	require.ErrorAs(t, err, &reject)
	if reason != "" {
		require.Equal(t, reason, reject.Reason)
	}
}

func (f *xmStrictFixture) requireServedBy(t *testing.T, body string, accountID int64) context.Context {
	t.Helper()
	ctx, err := f.begin(t, body)
	require.NoError(t, err)
	res, err := f.selectAccount(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, accountID, res.Account.ID)
	return ctx
}

func TestXMStrictNewSessionBindsAndConfirms(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	ctx, err := f.begin(t, xmStrictFresh)
	require.NoError(t, err)
	res, err := f.selectAccount(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), res.Account.ID)
	require.Equal(t, "p:1", f.cache.m["0:sid:"+xmStrictSID])
	require.False(t, XMStrictStickyPinned(ctx))

	f.svc.XMStrictStickyConfirm(ctx, 1)
	require.Equal(t, "c:1", f.cache.m["0:sid:"+xmStrictSID])
}

func TestXMStrictHistoryWithoutRecordsRejected(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.requireReject(t, xmStrictBody(xmStrictSID, xmStrictHist("yo")), "tip_not_ours")
	// 已绑定也不行：历史不是本网关生成的（升级前的会话、或塞进来的外来历史）。
	f.cache.m["0:sid:"+xmStrictSID] = "c:1"
	f.requireReject(t, xmStrictBody(xmStrictSID, xmStrictHist("yo")), "tip_not_ours")
}

func TestXMStrictConfirmedSessionPinnedEvenWhenLowerPriority(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.establish(t, xmStrictSID, 2)
	for _, body := range []string{xmStrictBody(xmStrictSID, xmStrictHist(xmStrictReplyA)), xmStrictFresh} {
		ctx := f.requireServedBy(t, body, 2)
		require.True(t, XMStrictStickyPinned(ctx))
	}
}

func TestXMStrictBoundAccountUnavailable(t *testing.T) {
	soon := time.Now().Add(2 * time.Minute)
	later := time.Now().Add(3 * time.Hour)
	g := int64(5)
	cases := map[string]struct {
		mutate    func(f *xmStrictFixture)
		shortTerm bool
		reason    string
	}{
		"rate limited long":  {func(f *xmStrictFixture) { f.repo.accountsByID[1].RateLimitResetAt = &later }, false, "限流中"},
		"rate limited short": {func(f *xmStrictFixture) { f.repo.accountsByID[1].RateLimitResetAt = &soon }, true, "限流中"},
		"disabled":           {func(f *xmStrictFixture) { f.repo.accountsByID[1].Status = StatusDisabled }, false, "账号已停用"},
		"error status":       {func(f *xmStrictFixture) { f.repo.accountsByID[1].Status = StatusError }, false, "账号状态异常"},
		"paused":             {func(f *xmStrictFixture) { f.repo.accountsByID[1].Schedulable = false }, false, "账号已暂停调度"},
		"moved out of group": {func(f *xmStrictFixture) { f.repo.accountsByID[1].GroupIDs = []int64{g} }, false, "账号已移出分组"},
		"deleted":            {func(f *xmStrictFixture) { delete(f.repo.accountsByID, 1) }, false, "账号已删除"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newXMStrictFixture(xmStrictAccounts()...)
			f.establish(t, xmStrictSID, 1)
			tc.mutate(f)
			ctx, err := f.begin(t, xmStrictBody(xmStrictSID, xmStrictHist(xmStrictReplyA)))
			require.NoError(t, err)
			_, err = f.selectAccount(ctx, nil)
			var unavailable *XMStrictUnavailableError
			require.ErrorAs(t, err, &unavailable)
			require.Equal(t, tc.shortTerm, unavailable.ShortTerm())
			require.Equal(t, tc.reason, unavailable.Reason)
			require.Equal(t, "c:1", f.cache.m["0:sid:"+xmStrictSID], "绑定不能被改")
			if name == "rate limited long" {
				require.False(t, unavailable.ETA.IsZero())
			}
		})
	}
}

func TestXMStrictSessionIDFreshRequestStillPinnedWhenConfirmedUnavailable(t *testing.T) {
	later := time.Now().Add(3 * time.Hour)
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.cache.m["0:sid:"+xmStrictSID] = "c:1"
	f.repo.accountsByID[1].RateLimitResetAt = &later
	ctx, err := f.begin(t, xmStrictFresh)
	require.NoError(t, err)
	_, err = f.selectAccount(ctx, nil)
	var unavailable *XMStrictUnavailableError
	require.ErrorAs(t, err, &unavailable, "同一个 session_id 的旁路请求（标题生成等）也不能换号")
}

func TestXMStrictPendingRebindsAfterFailure(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.cache.m["0:sid:"+xmStrictSID] = "p:1"
	ctx, err := f.begin(t, xmStrictFresh)
	require.NoError(t, err)
	res, err := f.selectAccount(ctx, map[int64]struct{}{1: {}})
	require.NoError(t, err)
	require.Equal(t, int64(2), res.Account.ID)
	require.Equal(t, "p:2", f.cache.m["0:sid:"+xmStrictSID])
}

func TestXMStrictPendingFollowedByConcurrentFirstRequest(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.cache.m["0:sid:"+xmStrictSID] = "p:2"
	ctx := f.requireServedBy(t, xmStrictFresh, 2)
	require.False(t, XMStrictStickyPinned(ctx), "pending + 无历史仍允许 failover")
}

func TestXMStrictFingerprintFreshRequestReroutesFromBrokenAccount(t *testing.T) {
	later := time.Now().Add(3 * time.Hour)
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.repo.accountsByID[1].RateLimitResetAt = &later
	p := xmStrictParse(t, xmStrictFPFresh)
	key := "fp:" + xmStrictFingerprint(9, "ua/1", p.SystemRaw(), p.MessagesRaw())
	f.cache.m["0:"+key] = "c:1"
	f.requireServedBy(t, xmStrictFPFresh, 2)
	require.Equal(t, "p:2", f.cache.m["0:"+key], "开场白相同的新对话改绑到可用账号")
}

func TestXMStrictDisabledGroupUntouched(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.svc.cfg.Gateway.ClaudeStrictStickyGroups = "123"
	ctx, err := f.begin(t, xmStrictBody(xmStrictSID, xmStrictHist("yo")))
	require.NoError(t, err)
	require.Nil(t, xmStrictSessionFromContext(ctx))
	require.Empty(t, f.cache.m)
}

func TestXMStrictFingerprintClaudeCodeSessionsDifferByPrompt(t *testing.T) {
	// Claude Code 的第一块是 CLAUDE.md / 日期 system-reminder，同项目当天都一样；真正的问题在后面。
	mk := func(prompt string) string {
		return `{"model":"m","system":[{"type":"text","text":"x-anthropic-billing-header: cch=1;"},{"type":"text","text":"You are Claude Code."}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>claudeMd ... Today's date is 2026-12-04.</system-reminder>"},{"type":"text","text":"` + prompt + `","cache_control":{"type":"ephemeral"}}]}]}`
	}
	ua := "claude-cli/2.1.333 (external, cli)"
	require.NotEqual(t, xmStrictFP(t, 1, ua, mk("修一下登录 bug")), xmStrictFP(t, 1, ua, mk("写个单测")))
	require.Equal(t, xmStrictFP(t, 1, ua, mk("修一下登录 bug")), xmStrictFP(t, 1, "claude-cli/2.1.400 (external, cli)", mk("修一下登录 bug")))
}

// ===== 历史末尾校验 =====

const xmStrictReplyB = "Next, I will update the tests so that every edge case of the parser is covered properly."

// xmStrictTwoTurns 在账号 1 上建立会话并完成第二轮（回复 xmStrictReplyB）。
func xmStrictTwoTurns(t *testing.T) *xmStrictFixture {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.establish(t, xmStrictSID, 1)
	require.Equal(t, int64(1), f.serve(t, xmStrictBody(xmStrictSID, xmStrictHist(xmStrictReplyA)), xmStrictReplyB))
	return f
}

func xmStrictTurns(assistants ...string) string {
	rest := []string{`{"role":"user","content":"more"}`}
	for _, a := range assistants {
		rest = append(rest, `{"role":"assistant","content":`+a+`}`, `{"role":"user","content":"go on"}`)
	}
	return xmStrictHist(xmStrictReplyA, rest...)
}

func TestXMStrictTailVerification(t *testing.T) {
	ours := xmStrictJSON(xmStrictReplyB)
	foreign := xmStrictJSON("Let me check the current state of the repository before I continue.")
	thinkingOnly := `[{"type":"thinking","thinking":"hmm","signature":"sig"}]`
	cases := []struct {
		name   string
		body   string
		reason string // "" = 放行
	}{
		{"tip ours", xmStrictTurns(ours), ""},
		{"tip ours, client added cache_control and dropped thinking", xmStrictTurns(`[{"type":"text","text":` + ours + `,"cache_control":{"type":"ephemeral"}}]`), ""},
		{"rewind to first reply", xmStrictHist(xmStrictReplyA), ""},
		{"channel switch: one foreign reply after ours (no smuggling)", xmStrictTurns(ours, foreign), "tip_not_ours"},
		{"Esc partial ≤128", xmStrictTurns(xmStrictJSON(xmStrictReplyB[:20])), ""},
		{"Esc partial only a few bytes", xmStrictTurns(xmStrictJSON("Ne")), ""},
		{"partial not a prefix of latest reply", xmStrictTurns(xmStrictJSON(xmStrictReplyA[:20])), "tip_not_ours"},
		{"partial with tool_use", xmStrictTurns(`[{"type":"text","text":` + xmStrictJSON(xmStrictReplyB[:20]) + `},{"type":"tool_use","id":"toolu_x","name":"x","input":{}}]`), "tip_not_ours"},
		{"Esc during thinking: prev ours", xmStrictTurns(ours, thinkingOnly), ""},
		{"Esc during thinking: prev foreign", xmStrictTurns(foreign, thinkingOnly), "prev_not_ours"},
		{"double Esc: prev partial, tip thinking-only", xmStrictTurns(xmStrictJSON(xmStrictReplyB[:30]), thinkingOnly), ""},
		{"Esc during thinking after rewind to first reply", xmStrictHist(xmStrictReplyA, `{"role":"user","content":"x"}`, `{"role":"assistant","content":`+thinkingOnly+`}`, `{"role":"user","content":"y"}`), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := xmStrictTwoTurns(t)
			body := xmStrictBody(xmStrictSID, tc.body)
			if tc.reason != "" {
				f.requireReject(t, body, tc.reason)
				return
			}
			f.requireServedBy(t, body, 1)
		})
	}
}

func TestXMStrictLongPartialReply(t *testing.T) {
	long := strings.Repeat("abcdefghij", 30) // 300 字节
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.establish(t, xmStrictSID, 1)
	f.serve(t, xmStrictBody(xmStrictSID, xmStrictHist(xmStrictReplyA)), long)
	// 半截 >128 字节：前 128 字节一致、总长不超。
	f.requireServedBy(t, xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(long[:200]))), 1)
	// 前 128 字节之后不一致也只看前 128 字节，但总长不能超过原回复。
	f.requireReject(t, xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(long+"extra"))), "tip_not_ours")
}

// ===== fork / 无 session_id =====

func TestXMStrictForkFollowsLineageAccount(t *testing.T) {
	f := xmStrictTwoTurns(t)
	// fork：新 session_id，历史原样复制。
	ctx := f.requireServedBy(t, xmStrictBody(xmStrictForkSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB))), 1)
	require.True(t, XMStrictStickyPinned(ctx))
	require.Equal(t, "c:1", f.cache.m["0:sid:"+xmStrictForkSID])
}

func TestXMStrictForkRejects(t *testing.T) {
	f := xmStrictTwoTurns(t)
	// 只有开场白相同：回复不是本网关生成的。
	f.requireReject(t, xmStrictBody(xmStrictForkSID, xmStrictHist("Hello there! What would you like to do?")), "")
	// 别的 API Key 复制同样的历史。
	_, _, err := f.svc.XMStrictStickyBegin(context.Background(), nil, 10, "ua/1", "", xmStrictParse(t, xmStrictBody(xmStrictForkSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB)))))
	var reject *XMStrictRejectError
	require.ErrorAs(t, err, &reject)
	// 会话绑定的账号和谱系账号不一致。
	f.cache.m["0:sid:"+xmStrictForkSID] = "c:2"
	f.requireReject(t, xmStrictBody(xmStrictForkSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB))), "lineage_account_mismatch")
}

func TestXMStrictNoSessionIDConversation(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	require.Equal(t, int64(1), f.serve(t, xmStrictFPFresh, xmStrictReplyA))
	// 第 2 轮：谱系在回复转发前已登记，直接命中。
	ctx := f.requireServedBy(t, xmStrictBody("", xmStrictHist(xmStrictReplyA)), 1)
	require.True(t, XMStrictStickyPinned(ctx))
	// 开场白相同、回复不是本网关生成的：400。
	f.requireReject(t, xmStrictBody("", xmStrictHist("reply B")), "")
	// 带历史却算不出谱系（第一条 assistant 只有 thinking）。
	f.requireReject(t, xmStrictBody("", `[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"s"}]},{"role":"user","content":"next"}]`), "no_lineage")
}

// ===== 回复截取 =====

func TestXMStrictIncompleteStreamNotRecorded(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	ctx, err := f.begin(t, xmStrictFresh)
	require.NoError(t, err)
	f.serveSSE(ctx, 1, xmStrictTextReplyEvents("partial reply"), false)
	require.Empty(t, f.cache.replies, "没有 message_stop 的回复不记录")
}

func TestXMStrictNonStreamingReplyRecorded(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	ctx, err := f.begin(t, xmStrictFPFresh)
	require.NoError(t, err)
	f.svc.xmStrictObserveResponseBody(xmStrictGin(ctx), &Account{ID: 2},
		[]byte(`{"content":[{"type":"thinking","thinking":"t"},{"type":"text","text":"  reply N  "},{"type":"tool_use","id":"toolu_01X","name":"x","input":{}}]}`))
	next := xmStrictBody("", `[{"role":"user","content":"hi"},`+
		`{"role":"assistant","content":[{"type":"text","text":"reply N"},{"type":"tool_use","id":"toolu_01X","name":"x","input":{}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01X","content":"ok"}]}]`)
	f.requireServedBy(t, next, 2)
}

func TestXMStrictReplyHashingSymmetric(t *testing.T) {
	p := xmStrictParse(t, `{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"text","text":"\n line 中\n"},{"type":"text","text":"   "},{"type":"tool_use","id":"toolu_1","name":"x","input":{}}]},{"role":"user","content":"x"}]}`)
	ins := xmStrictInspect(9, "ua/1", p.SystemRaw(), p.MessagesRaw())
	capture := &xmStrictReplyCapture{}
	capture.start(0, false, "\n line 中\n")
	capture.start(1, false, "   ")
	capture.start(2, true, "toolu_1")
	got := capture.info()
	require.Equal(t, ins.tip.fingerprint, got.fingerprint)
	require.Equal(t, ins.exchange, xmStrictExchange(ins.openingState, got.parts))
}

// ===== 压缩请求 =====

const xmStrictCompactPrompt = "Your task is to create a detailed summary of the conversation so far, paying close attention to the user's explicit requests."

func TestXMStrictCompactionAllowedForClaudeCode(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	foreign := xmStrictBody(xmStrictForkSID, `[{"role":"user","content":"hi"},`+
		`{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"foreign-sig"},{"type":"text","text":"let me look"},{"type":"tool_use","id":"toolu_9","name":"Read","input":{"path":"a.go"}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":[{"type":"text","text":"package a"}]},{"type":"text","text":`+xmStrictJSON(xmStrictCompactPrompt)+`}]}]`)

	// 不是 Claude Code：照样拦。
	_, _, err := f.beginCC(t, foreign, false)
	var reject *XMStrictRejectError
	require.ErrorAs(t, err, &reject)

	ctx, newBody, err := f.beginCC(t, foreign, true)
	require.NoError(t, err)
	require.NotNil(t, newBody)
	msgs := gjson.GetBytes(newBody, "messages")
	require.Equal(t, int64(3), msgs.Get("#").Int())
	require.NotContains(t, string(newBody), "foreign-sig")
	require.NotContains(t, string(newBody), `"tool_use"`)
	require.NotContains(t, string(newBody), `"tool_result"`)
	require.Contains(t, msgs.Get("1.content.1.text").String(), "[tool_use Read]")
	require.Contains(t, msgs.Get("2.content.0.text").String(), "[tool_result] package a")
	require.Equal(t, xmStrictCompactPrompt, msgs.Get("2.content.1.text").String())

	// 路由：正常调度并建立绑定；压缩后的"摘要 + 新问题"落到同一账号。
	res, err := f.selectAccount(ctx, nil)
	require.NoError(t, err)
	f.svc.XMStrictStickyConfirm(ctx, res.Account.ID)
	after := xmStrictBody(xmStrictForkSID, `[{"role":"user","content":"This session is being continued from a previous conversation. Summary: ..."}]`)
	f.requireServedBy(t, after, res.Account.ID)
}

func TestXMStrictSanitizeCompactionMergesAndStartsWithUser(t *testing.T) {
	out, err := xmStrictSanitizeCompactionBody([]byte(`{"model":"m","messages":[` +
		`{"role":"assistant","content":[{"type":"redacted_thinking","data":"x"},{"type":"text","text":"a1"}]},` +
		`{"role":"assistant","content":"a2"},` +
		`{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA"},"cache_control":{"type":"ephemeral"}}]},` +
		`{"role":"user","content":"   "}]}`))
	require.NoError(t, err)
	msgs := gjson.GetBytes(out, "messages")
	require.Equal(t, int64(3), msgs.Get("#").Int())
	require.Equal(t, "user", msgs.Get("0.role").String())
	require.Equal(t, "assistant", msgs.Get("1.role").String())
	require.Equal(t, int64(2), msgs.Get("1.content.#").Int(), "相邻 assistant 合并")
	require.Equal(t, "image", msgs.Get("2.content.0.type").String())
	require.False(t, msgs.Get("2.content.0.cache_control").Exists())
	require.Equal(t, "m", gjson.GetBytes(out, "model").String())
}

// ===== Esc 中断（本网关账号上发生的都要放行）=====

// streamThenDisconnect 上游流式回复：先发 before 个事件，客户端断开（请求 context 取消），
// 再发剩下的；finish 为 false 时停在"上游还在生成"。
func (f *xmStrictFixture) streamThenDisconnect(t *testing.T, ctx context.Context, accountID int64, events []string, before int, finish bool) {
	t.Helper()
	reqCtx, cancel := context.WithCancel(ctx)
	c := xmStrictGin(reqCtx)
	acc := &Account{ID: accountID}
	all := append([]string{`{"type":"message_start","message":{"id":"msg_x","content":[]}}`}, events...)
	if finish {
		all = append(all, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`)
	}
	for i, ev := range all {
		if i == before+1 {
			cancel()
		}
		f.svc.xmStrictObserveSSE(c, acc, ev)
	}
	cancel()
}

func TestXMStrictEscThenImmediateMessageBeforeUpstreamEnds(t *testing.T) {
	f := xmStrictTwoTurns(t)
	ctx, err := f.begin(t, xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB))))
	require.NoError(t, err)
	_, err = f.selectAccount(ctx, nil)
	require.NoError(t, err)
	reply := "I will now rewrite the parser so that it handles nested quotes and escapes correctly."
	// 客户端拿到前半段文本后按 Esc；上游还在生成，没有 message_stop。
	f.streamThenDisconnect(t, ctx, 1, xmStrictTextReplyEvents(reply), 5, false)
	partial := reply[:len(reply)/2]
	next := xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB), xmStrictJSON(partial)))
	f.requireServedBy(t, next, 1)
}

func TestXMStrictEscThenUpstreamFinishesReplacesProvisional(t *testing.T) {
	f := xmStrictTwoTurns(t)
	ctx, err := f.begin(t, xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB))))
	require.NoError(t, err)
	reply := "I will now rewrite the parser so that it handles nested quotes and escapes correctly."
	f.streamThenDisconnect(t, ctx, 1, xmStrictTextReplyEvents(reply), 5, true)
	prefixes := f.cache.prefixes["0:sid:"+xmStrictSID]
	require.Len(t, prefixes, 2)
	require.Equal(t, len(reply), prefixes[0].TextLen, "完整回复覆盖了临时前缀")
	require.Equal(t, len(xmStrictReplyB), prefixes[1].TextLen, "上一条回复的前缀还在（连续两次 Esc 要用）")
	f.requireServedBy(t, xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB), xmStrictJSON(reply[:10]))), 1)
}

func TestXMStrictEscDuringFirstReplyOfSession(t *testing.T) {
	reply := "Let me take a look at the repository layout first, then I will propose a plan."
	t.Run("text partial", func(t *testing.T) {
		f := newXMStrictFixture(xmStrictAccounts()...)
		ctx, err := f.begin(t, xmStrictFresh)
		require.NoError(t, err)
		res, err := f.selectAccount(ctx, nil)
		require.NoError(t, err)
		f.streamThenDisconnect(t, ctx, res.Account.ID, xmStrictTextReplyEvents(reply), 5, true)
		f.svc.XMStrictStickyConfirm(ctx, res.Account.ID)
		hist := xmStrictBody(xmStrictSID, `[{"role":"user","content":"hi"},{"role":"assistant","content":`+xmStrictJSON(reply[:20])+`},`+
			`{"role":"user","content":"[Request interrupted by user]"},{"role":"user","content":"actually do X"}]`)
		f.requireServedBy(t, hist, res.Account.ID)
	})
	t.Run("thinking only", func(t *testing.T) {
		f := newXMStrictFixture(xmStrictAccounts()...)
		require.Equal(t, int64(1), f.serve(t, xmStrictFresh, reply))
		hist := xmStrictBody(xmStrictSID, `[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"..","signature":"s"}]},{"role":"user","content":"actually do X"}]`)
		f.requireServedBy(t, hist, 1)
		// 没有绑定（fork / 无 session_id）时不放行。
		f.requireReject(t, xmStrictBody(xmStrictForkSID, `[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"..","signature":"s"}]},{"role":"user","content":"actually do X"}]`), "")
	})
}

func TestXMStrictEscAfterCompletedToolUse(t *testing.T) {
	f := xmStrictTwoTurns(t)
	ctx, err := f.begin(t, xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB))))
	require.NoError(t, err)
	events := []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Reading both files."}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_A1","name":"Read","input":{}}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_A2","name":"Read","input":{}}}`,
	}
	f.serveSSE(ctx, 1, events, true)
	// 客户端只保留了文本和第一个完整的工具调用。
	partial := `[{"type":"text","text":"Reading both files."},{"type":"tool_use","id":"toolu_A1","name":"Read","input":{}}]`
	f.requireServedBy(t, xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB), partial)), 1)
	// 工具调用 id 不是我们生成的：拒绝。
	forged := `[{"type":"text","text":"Reading both files."},{"type":"tool_use","id":"toolu_FOREIGN","name":"Read","input":{}}]`
	f.requireReject(t, xmStrictBody(xmStrictSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB), forged)), "tip_not_ours")
}

func TestXMStrictForkAdoptedThenRetryBeforeNewReply(t *testing.T) {
	f := xmStrictTwoTurns(t)
	body := xmStrictBody(xmStrictForkSID, xmStrictTurns(xmStrictJSON(xmStrictReplyB)))
	f.requireServedBy(t, body, 1)
	// 第一次请求上游失败、客户端重试：fork 已绑定但自己还没有回复记录，靠谱系记录校验。
	f.requireServedBy(t, body, 1)
}

// ===== 400 后静默压缩重试 =====

func TestXMStrictAutoCompactSilentRetry(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	// 会话带外来历史（在别的渠道聊过）：有 thinking 块和工具调用。
	foreign := xmStrictBody(xmStrictSID, `[{"role":"user","content":"hi"},`+
		`{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig"},`+
		`{"type":"text","text":"Let me read the file."},`+
		`{"type":"tool_use","id":"toolu_01","name":"Read","input":{"path":"a.go"}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"package a"},{"type":"text","text":"now what?"}]}]`)
	_, err := f.begin(t, foreign)
	var reject *XMStrictRejectError
	require.ErrorAs(t, err, &reject, "重试前先被拒")

	// handler 的静默重试：清洗 + auto-compact 标记后再走 begin，应作为新会话放行。
	parsed := xmStrictParse(t, foreign)
	cleaned, cleanErr := f.svc.XMStrictSanitizeBody(parsed.Body.Bytes())
	require.NoError(t, cleanErr)
	require.NotContains(t, string(cleaned), "sig", "thinking 已删")
	require.NotContains(t, string(cleaned), `"tool_use"`, "tool_use 已转文本")
	require.Contains(t, string(cleaned), "Let me read the file.", "文本保留")
	require.Contains(t, string(cleaned), "[tool_use Read]", "工具调用转文本")
	require.Contains(t, string(cleaned), "[tool_result] package a", "工具结果转文本")

	require.NoError(t, parsed.ReplaceBody(cleaned))
	retryCtx := XMStrictSetAutoCompact(context.Background())
	ctx2, _, err := f.svc.XMStrictStickyBegin(retryCtx, nil, 9, "ua/1", "", parsed)
	require.NoError(t, err, "清洗后按新会话放行")
	require.NotNil(t, xmStrictSessionFromContext(ctx2))
	res, err := f.selectAccount(ctx2, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), res.Account.ID)
	f.svc.XMStrictStickyConfirm(ctx2, res.Account.ID)
	require.Equal(t, "c:1", f.cache.m["0:sid:"+xmStrictSID], "绑定建立")

	// 下一轮：不带历史的普通请求落到同一账号。
	f.requireServedBy(t, xmStrictFresh, 1)
}

func TestXMStrictAutoCompactNotClaudeCodeClient(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	// 普通 API 客户端带外来历史：xmStrictIsCompactionRequest 需要 CC 客户端 + 指令文本，
	// 但 auto-compact 标记不依赖这些。
	parsed := xmStrictParse(t, xmStrictBody("", xmStrictTurns(xmStrictJSON("foreign"))))
	cleaned, err := f.svc.XMStrictSanitizeBody(parsed.Body.Bytes())
	require.NoError(t, err)
	require.NoError(t, parsed.ReplaceBody(cleaned))
	ctx2, _, err := f.svc.XMStrictStickyBegin(XMStrictSetAutoCompact(context.Background()), nil, 9, "ua/1", "", parsed)
	require.NoError(t, err)
	require.NotNil(t, xmStrictSessionFromContext(ctx2))
}
