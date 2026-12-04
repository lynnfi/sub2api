//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

func TestXMStrictSessionKeySources(t *testing.T) {
	sid := "0f9c8a52-1d7e-4a40-9f6b-2a1b3c4d5e6f"
	body := `{"model":"m","metadata":{"user_id":"user_` + fmt.Sprintf("%064x", 1) + `_account__session_` + sid + `"},"messages":[{"role":"user","content":"hi"}]}`
	key, src := xmStrictSessionKey(xmStrictParse(t, body), 1, "claude-cli/2.1.0", "")
	require.Equal(t, "sid:"+sid, key)
	require.Equal(t, XMStrictSourceSessionID, src)

	plain := xmStrictParse(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	key, src = xmStrictSessionKey(plain, 1, "x", "hdr-session")
	require.Equal(t, "sid:hdr-session", key)
	require.Equal(t, XMStrictSourceSessionID, src)

	key, src = xmStrictSessionKey(plain, 1, "x", "")
	require.Equal(t, XMStrictSourceFingerprint, src)
	require.Regexp(t, `^fp:[0-9a-f]+$`, key)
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
	m map[string]string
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
	cache := &xmStrictCacheMock{m: map[string]string{}}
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
	xmStrictFresh     = `{"model":"claude-sonnet-4-6","metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"` + xmStrictSID + `\"}"},"messages":[{"role":"user","content":"hi"}]}`
	xmStrictWithHist  = `{"model":"claude-sonnet-4-6","metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"` + xmStrictSID + `\"}"},"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"more"}]}`
	xmStrictFPFresh   = `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`
	xmStrictModelName = "claude-sonnet-4-6"
)

func (f *xmStrictFixture) begin(t *testing.T, body string) (context.Context, error) {
	t.Helper()
	return f.svc.XMStrictStickyBegin(context.Background(), nil, 9, "ua/1", "", xmStrictParse(t, body))
}

func (f *xmStrictFixture) selectAccount(ctx context.Context, excluded map[int64]struct{}) (*AccountSelectionResult, error) {
	return f.svc.SelectAccountWithLoadAwareness(ctx, nil, "", xmStrictModelName, excluded, "", 0)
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

func TestXMStrictHistoryWithoutBindingRejected(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	_, err := f.begin(t, xmStrictWithHist)
	var reject *XMStrictRejectError
	require.ErrorAs(t, err, &reject)
	require.Equal(t, http.StatusBadRequest, reject.Status())
}

func TestXMStrictConfirmedSessionPinnedEvenWhenLowerPriority(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.cache.m["0:sid:"+xmStrictSID] = "c:2"
	for _, body := range []string{xmStrictWithHist, xmStrictFresh} {
		ctx, err := f.begin(t, body)
		require.NoError(t, err)
		res, err := f.selectAccount(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, int64(2), res.Account.ID)
		require.True(t, XMStrictStickyPinned(ctx))
	}
}

func TestXMStrictBoundAccountUnavailable(t *testing.T) {
	soon := time.Now().Add(2 * time.Minute)
	later := time.Now().Add(3 * time.Hour)
	g := int64(5)
	cases := map[string]struct {
		mutate    func(a *Account)
		shortTerm bool
		reason    string
	}{
		"rate limited long":  {func(a *Account) { a.RateLimitResetAt = &later }, false, "限流中"},
		"rate limited short": {func(a *Account) { a.RateLimitResetAt = &soon }, true, "限流中"},
		"disabled":           {func(a *Account) { a.Status = StatusDisabled }, false, "账号已停用"},
		"error status":       {func(a *Account) { a.Status = StatusError }, false, "账号状态异常"},
		"paused":             {func(a *Account) { a.Schedulable = false }, false, "账号已暂停调度"},
		"moved out of group": {func(a *Account) { a.GroupIDs = []int64{g} }, false, "账号已移出分组"},
		"deleted":            {func(a *Account) { a.ID = 99 }, false, "账号已删除"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			accounts := xmStrictAccounts()
			tc.mutate(&accounts[0])
			f := newXMStrictFixture(accounts...)
			f.cache.m["0:sid:"+xmStrictSID] = "c:1"
			ctx, err := f.begin(t, xmStrictWithHist)
			require.NoError(t, err)
			_, err = f.selectAccount(ctx, nil)
			var unavailable *XMStrictUnavailableError
			require.ErrorAs(t, err, &unavailable)
			require.Equal(t, tc.shortTerm, unavailable.ShortTerm())
			require.Equal(t, tc.reason, unavailable.Reason)
			require.Equal(t, "c:1", f.cache.m["0:sid:"+xmStrictSID], "绑定不能被改")
			if !tc.shortTerm && name == "rate limited long" {
				require.False(t, unavailable.ETA.IsZero())
			}
		})
	}
}

func TestXMStrictSessionIDFreshRequestStillPinnedWhenConfirmedUnavailable(t *testing.T) {
	later := time.Now().Add(3 * time.Hour)
	accounts := xmStrictAccounts()
	accounts[0].RateLimitResetAt = &later
	f := newXMStrictFixture(accounts...)
	f.cache.m["0:sid:"+xmStrictSID] = "c:1"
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
	ctx, err := f.begin(t, xmStrictFresh)
	require.NoError(t, err)
	res, err := f.selectAccount(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), res.Account.ID, "并发的首轮请求跟随已占位的账号")
	require.False(t, XMStrictStickyPinned(ctx), "pending + 无历史仍允许 failover")
}

func TestXMStrictFingerprintFreshRequestReroutesFromBrokenAccount(t *testing.T) {
	later := time.Now().Add(3 * time.Hour)
	accounts := xmStrictAccounts()
	accounts[0].RateLimitResetAt = &later
	f := newXMStrictFixture(accounts...)
	key, _ := xmStrictSessionKey(xmStrictParse(t, xmStrictFPFresh), 9, "ua/1", "")
	f.cache.m["0:"+key] = "c:1"

	ctx, err := f.begin(t, xmStrictFPFresh)
	require.NoError(t, err)
	res, err := f.selectAccount(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), res.Account.ID)
	require.Equal(t, "p:2", f.cache.m["0:"+key], "开场白相同的新对话改绑到可用账号")
}

func TestXMStrictDisabledGroupUntouched(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.svc.cfg.Gateway.ClaudeStrictStickyGroups = "123"
	ctx, err := f.begin(t, xmStrictWithHist)
	require.NoError(t, err)
	require.Nil(t, xmStrictSessionFromContext(ctx))
	require.Empty(t, f.cache.m)
}

func TestXMStrictAdoptsLegacyStickyBinding(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	// 开关刚打开：strict 绑定为空，但官方粘性会话里有这个 session 的绑定（键就是 session_id）。
	f.cache.sessionBindings = map[string]int64{xmStrictSID: 2}
	ctx, err := f.begin(t, xmStrictWithHist)
	require.NoError(t, err)
	require.Equal(t, "c:2", f.cache.m["0:sid:"+xmStrictSID])
	res, err := f.selectAccount(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), res.Account.ID)
	require.True(t, XMStrictStickyPinned(ctx))
}

func TestXMStrictFingerprintHistoryNotAdoptedFromLegacy(t *testing.T) {
	f := newXMStrictFixture(xmStrictAccounts()...)
	f.cache.sessionBindings = map[string]int64{"whatever": 2}
	_, err := f.begin(t, `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"more"}]}`)
	var reject *XMStrictRejectError
	require.ErrorAs(t, err, &reject)
}
