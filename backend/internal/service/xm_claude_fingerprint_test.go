//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	xmTestSeedKeyID  = int64(77)
	xmTestOtherKeyID = int64(78)
	// 种子电脑上 Claude Code 自己的 device_id（不能出现在上游）
	xmTestDeviceID = "c3b258c3f94a8145edfe4918f0e915633d4a0f274f733647e0d2fb087c2ef674"
	// 账号自己的 device_id（建种子 key 时生成）
	xmTestAccountClientID = "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f809"
	xmTestSessionID       = "91dd3252-b17f-49ff-b865-17cbfc40b768"
	xmTestVSCodeUA        = "claude-cli/2.1.333 (external, claude-vscode, agent-sdk/0.3.333)"
	xmTestAccountUUID     = "11111111-2222-4333-8444-555555555555"
)

// ===== 测试桩 =====

type xmAccountRepoStub struct {
	AccountRepository
	mu      sync.Mutex
	updates []map[string]any
}

func (r *xmAccountRepoStub) UpdateExtra(_ context.Context, _ int64, updates map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, updates)
	return nil
}

func (r *xmAccountRepoStub) SetError(context.Context, int64, string) error { return nil }

// GetByID 返回 nil：模拟库里也还没有 device_id，由调用方生成。
func (r *xmAccountRepoStub) GetByID(context.Context, int64) (*Account, error) { return nil, nil }

func (r *xmAccountRepoStub) updateCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.updates)
}

// xmRecordingUpstream 记录发往上游的请求，/v1/messages 返回最小的成功响应。
type xmRecordingUpstream struct {
	mu   sync.Mutex
	reqs []*http.Request
	body [][]byte
}

func (u *xmRecordingUpstream) Do(req *http.Request, proxyURL string, accountID int64, c int) (*http.Response, error) {
	return u.DoWithTLS(req, proxyURL, accountID, c, nil)
}

func (u *xmRecordingUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	u.mu.Lock()
	u.reqs = append(u.reqs, req)
	u.body = append(u.body, body)
	u.mu.Unlock()
	if strings.Contains(req.URL.Path, "count_tokens") {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"input_tokens":10}`))}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",` +
			`"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":1}}`))}, nil
}

func (u *xmRecordingUpstream) lastMessages(t *testing.T) (*http.Request, []byte) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := len(u.reqs) - 1; i >= 0; i-- {
		if !strings.Contains(u.reqs[i].URL.Path, "count_tokens") {
			return u.reqs[i], u.body[i]
		}
	}
	t.Fatal("no /v1/messages request sent upstream")
	return nil, nil
}

func newXMTestGatewayService(upstream HTTPUpstream, gate bool, repo AccountRepository) *GatewayService {
	// 转发设置是包级缓存，别的测试可能留下"系统提示词注入关闭"，这里清掉让它从下面的桩重新读。
	gatewayForwardingCache.Store(&cachedGatewayForwardingSettings{})
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize, ClaudeOAuthFingerprintGate: gate}}
	settings := NewSettingService(&settingRepoStub{values: map[string]string{
		SettingKeyEnableFingerprintUnification:           "true",
		SettingKeyEnableClaudeOAuthSystemPromptInjection: "true",
	}}, cfg)
	return &GatewayService{
		cfg:                  cfg,
		responseHeaderFilter: compileResponseHeaderFilter(cfg),
		httpUpstream:         upstream,
		rateLimitService:     &RateLimitService{},
		deferredService:      &DeferredService{},
		identityService:      NewIdentityService(&stubIdentityCache{}),
		accountRepo:          repo,
		settingService:       settings,
	}
}

func xmTestSnapshot() *XMClaudeFingerprint {
	return &XMClaudeFingerprint{
		ClientID:   xmTestAccountClientID,
		UserAgent:  xmTestVSCodeUA,
		Version:    "2.1.333",
		Entrypoint: "claude-vscode",
		Headers: map[string]string{
			"X-Stainless-Lang":            "js",
			"X-Stainless-Package-Version": "0.128.0",
			"X-Stainless-OS":              "MacOS",
			"X-Stainless-Arch":            "arm64",
			"X-Stainless-Runtime":         "node",
			"X-Stainless-Runtime-Version": "v26.12.1",
			"X-Stainless-Timeout":         "600",
			"x-app":                       "cli",
		},
		SessionHeader:  true,
		SeededAPIKeyID: xmTestSeedKeyID,
	}
}

func xmTestAccount(ready bool) *Account {
	extra := map[string]any{
		XMClaudeSeedAPIKeyExtraKey: float64(xmTestSeedKeyID), // 从数据库读出来是 float64
		XMClaudeClientIDExtraKey:   xmTestAccountClientID,
		"account_uuid":             xmTestAccountUUID,
	}
	if ready {
		extra[XMClaudeFingerprintExtraKey] = xmTestSnapshot().toExtraValue()
	}
	return &Account{
		ID:          901,
		Name:        "xm-fp",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token"},
		Extra:       extra,
		Status:      StatusActive,
		Schedulable: true,
	}
}

func xmTestCCHeaders(ua, os string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", ua)
	h.Set("X-Stainless-Lang", "js")
	h.Set("X-Stainless-Package-Version", "0.128.0")
	h.Set("X-Stainless-OS", os)
	h.Set("X-Stainless-Arch", "arm64")
	h.Set("X-Stainless-Runtime", "node")
	h.Set("X-Stainless-Runtime-Version", "v26.12.1")
	h.Set("X-Stainless-Timeout", "600")
	h.Set("x-app", "cli")
	h.Set("anthropic-beta", "claude-code-20250219,oauth-2025-04-20")
	h.Set("anthropic-version", "2023-06-01")
	h.Set("X-Claude-Code-Session-Id", xmTestSessionID)
	return h
}

func xmTestCCBody(version, entrypoint string, maxTokens int) string {
	return fmt.Sprintf(`{"model":"claude-opus-5-5","max_tokens":%d,"stream":false,`+
		`"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=%s.ad8; cc_entrypoint=%s;"},`+
		`{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}],`+
		`"metadata":{"user_id":"{\"device_id\":\"%s\",\"account_uuid\":\"\",\"session_id\":\"%s\"}"},`+
		`"messages":[{"role":"user","content":"hello there"}]}`, maxTokens, version, entrypoint, xmTestDeviceID, xmTestSessionID)
}

func xmTestCtx(apiKeyID int64, isCC bool, version string) context.Context {
	ctx := WithXMGatewayRequestIdentity(context.Background(), apiKeyID, "203.0.113.7")
	ctx = SetClaudeCodeClient(ctx, isCC)
	if version != "" {
		ctx = SetClaudeCodeVersion(ctx, version)
	}
	return ctx
}

func xmForward(t *testing.T, svc *GatewayService, ctx context.Context, account *Account, headers http.Header, body string) (*ForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
	for k, v := range headers {
		c.Request.Header[k] = v
	}
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	return svc.Forward(ctx, c, account, parsed)
}

// ===== 采集条件 =====

func TestXMBuildClaudeFingerprintFromRequest(t *testing.T) {
	snap, reason := xmBuildClaudeFingerprintFromRequest(xmTestCCHeaders(xmTestVSCodeUA, "MacOS"), []byte(xmTestCCBody("2.1.333", "claude-vscode", 1024)))
	require.NotNil(t, snap, reason)
	require.Equal(t, "2.1.333", snap.Version)
	require.Equal(t, "claude-vscode", snap.Entrypoint)
	require.Equal(t, xmTestVSCodeUA, snap.UserAgent)
	require.Empty(t, snap.ClientID, "不采集种子电脑的 device_id，由调用方填账号自己的")
	require.Equal(t, "MacOS", snap.Headers["X-Stainless-OS"])
	require.Equal(t, "600", snap.Headers["X-Stainless-Timeout"])
	require.Equal(t, "cli", snap.Headers["x-app"])
	require.True(t, snap.SessionHeader)

	t.Run("missing stainless header", func(t *testing.T) {
		h := xmTestCCHeaders(xmTestVSCodeUA, "MacOS")
		h.Del("X-Stainless-Runtime-Version")
		snap, reason := xmBuildClaudeFingerprintFromRequest(h, []byte(xmTestCCBody("2.1.333", "claude-vscode", 1024)))
		require.Nil(t, snap)
		require.Contains(t, reason, "X-Stainless-Runtime-Version")
	})
	t.Run("billing version differs from UA", func(t *testing.T) {
		snap, _ := xmBuildClaudeFingerprintFromRequest(xmTestCCHeaders(xmTestVSCodeUA, "MacOS"), []byte(xmTestCCBody("2.1.330", "claude-vscode", 1024)))
		require.Nil(t, snap)
	})
	t.Run("max_tokens=1 probe", func(t *testing.T) {
		snap, _ := xmBuildClaudeFingerprintFromRequest(xmTestCCHeaders(xmTestVSCodeUA, "MacOS"), []byte(xmTestCCBody("2.1.333", "claude-vscode", 1)))
		require.Nil(t, snap)
	})
	t.Run("non claude-cli UA", func(t *testing.T) {
		snap, _ := xmBuildClaudeFingerprintFromRequest(xmTestCCHeaders("Python-urllib/3.14", "Linux"), []byte(xmTestCCBody("2.1.333", "cli", 1024)))
		require.Nil(t, snap)
	})
}

// ===== 调度门控 =====

func TestXMClaudeGateAllows(t *testing.T) {
	on := newXMTestGatewayService(nil, true, nil)
	off := newXMTestGatewayService(nil, false, nil)
	notReady, ready := xmTestAccount(false), xmTestAccount(true)

	require.True(t, off.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, false, ""), notReady), "开关关闭不拦")

	require.True(t, on.xmClaudeGateAllows(xmTestCtx(xmTestSeedKeyID, true, "2.1.320"), notReady), "未就绪：种子 key 的 CC 请求放行")
	require.False(t, on.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, true, "2.1.333"), notReady), "未就绪：别的 key 不行")
	require.False(t, on.xmClaudeGateAllows(xmTestCtx(xmTestSeedKeyID, false, ""), notReady), "未就绪：种子 key 的脚本也不行")
	require.False(t, on.xmClaudeGateAllows(context.Background(), notReady), "没有请求身份按非种子处理")

	require.True(t, on.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, false, ""), ready), "就绪：伪装路径放行")
	require.True(t, on.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, true, "2.1.333"), ready))
	require.True(t, on.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, true, "2.1.340"), ready))

	// 快照 2.1.333：最多落后 5 个补丁版本，即 2.1.328 及以上可用
	require.True(t, on.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, true, "2.1.330"), ready), "落后 3 个补丁版本：放行")
	require.True(t, on.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, true, "2.1.328"), ready), "落后正好 5 个：放行")
	require.False(t, on.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, true, "2.0.999"), ready), "major.minor 更低：拒绝")

	ctx := xmTestCtx(xmTestOtherKeyID, true, "2.1.327")
	require.False(t, on.xmClaudeGateAllows(ctx, ready), "落后 6 个补丁版本：拒绝")
	need, have, rejected := XMClaudeGateVersionRejection(ctx)
	require.True(t, rejected)
	require.Equal(t, "2.1.328", need, "提示的是最低可用版本，不是快照版本")
	require.Equal(t, "2.1.327", have)
	err := xmWrapGateSelectionError(ctx, ErrNoAvailableAccounts)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Contains(t, err.Error(), "upgrade to 2.1.328")

	apiKeyAccount := &Account{ID: 5, Platform: PlatformAnthropic, Type: AccountTypeAPIKey}
	require.True(t, on.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, false, ""), apiKeyAccount), "API key 账号不受影响")
}

// ===== 采集写入 =====

func TestXMMaybeSeedClaudeFingerprint(t *testing.T) {
	repo := &xmAccountRepoStub{}
	cache := &stubIdentityCache{}
	svc := newXMTestGatewayService(nil, true, repo)
	svc.identityService = NewIdentityService(cache)
	gin.SetMode(gin.TestMode)
	newGin := func(ua string, body string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		c.Request.Header = xmTestCCHeaders(ua, "MacOS")
		return c
	}

	account := xmTestAccount(false)
	body := xmTestCCBody("2.1.333", "claude-vscode", 1024)
	svc.xmMaybeSeedClaudeFingerprint(xmTestCtx(xmTestOtherKeyID, true, "2.1.333"), newGin(xmTestVSCodeUA, body), account, []byte(body))
	require.Empty(t, repo.updates, "非种子 key 不能写快照")

	svc.xmMaybeSeedClaudeFingerprint(xmTestCtx(xmTestSeedKeyID, false, ""), newGin(xmTestVSCodeUA, body), account, []byte(body))
	require.Empty(t, repo.updates, "种子 key 但没过严格校验不能写快照")

	svc.xmMaybeSeedClaudeFingerprint(xmTestCtx(xmTestSeedKeyID, true, "2.1.333"), newGin(xmTestVSCodeUA, body), account, []byte(body))
	require.Len(t, repo.updates, 1)
	snap, ok := XMClaudeFingerprintFromAccount(account)
	require.True(t, ok)
	require.Equal(t, "2.1.333", snap.Version)
	require.Equal(t, xmTestAccountClientID, snap.ClientID, "快照用账号自己的 device_id")
	require.Equal(t, xmTestSeedKeyID, snap.SeededAPIKeyID)
	require.Equal(t, "203.0.113.7", snap.SeededIP)
	require.NotNil(t, cache.lastSet, "Redis 指纹同步成快照")
	require.Equal(t, xmTestVSCodeUA, cache.lastSet.UserAgent)

	// 同版本不覆盖
	svc.xmMaybeSeedClaudeFingerprint(xmTestCtx(xmTestSeedKeyID, true, "2.1.333"), newGin(xmTestVSCodeUA, body), account, []byte(body))
	require.Len(t, repo.updates, 1)

	// 种子机升级到 2.1.335：快照不自动升级，只记为待升级
	newUA := "claude-cli/2.1.335 (external, cli)"
	newBody := strings.Replace(xmTestCCBody("2.1.335", "cli", 1024), xmTestDeviceID, strings.Repeat("ab", 32), 1)
	seedNew := func() {
		svc.xmMaybeSeedClaudeFingerprint(xmTestCtx(xmTestSeedKeyID, true, "2.1.335"), newGin(newUA, newBody), account, []byte(newBody))
	}
	seedNew()
	require.Len(t, repo.updates, 2)
	snap, _ = XMClaudeFingerprintFromAccount(account)
	require.Equal(t, "2.1.333", snap.Version, "已有快照不会被种子 key 的新版本自动替换")
	require.Equal(t, xmTestVSCodeUA, snap.UserAgent)
	pending, ok := XMClaudePendingFingerprintFromAccount(account)
	require.True(t, ok, "新版本记为待升级")
	require.Equal(t, "2.1.335", pending.Version)
	require.Equal(t, newUA, pending.UserAgent)

	// 同一个版本只写一次，不会每个请求都落库
	seedNew()
	require.Len(t, repo.updates, 2)

	// 管理员在面板里手动升级
	updates, promoted, err := xmPromotePendingClaudeFingerprint(account)
	require.NoError(t, err)
	require.Equal(t, "2.1.335", promoted.Version)
	require.Contains(t, updates, XMClaudeFingerprintPendingExtraKey)
	require.Nil(t, updates[XMClaudeFingerprintPendingExtraKey], "升级后清掉待升级记录")
	for k, v := range updates {
		xmSetAccountExtra(account, k, v)
	}
	snap, _ = XMClaudeFingerprintFromAccount(account)
	require.Equal(t, "2.1.335", snap.Version)
	require.Equal(t, "cli", snap.Entrypoint)
	require.Equal(t, newUA, snap.UserAgent)
	require.Equal(t, xmTestAccountClientID, snap.ClientID, "升级不换 device_id，也不跟着种子电脑变")
	_, ok = XMClaudePendingFingerprintFromAccount(account)
	require.False(t, ok)

	// 没有待升级记录时不能升级
	_, _, err = xmPromotePendingClaudeFingerprint(account)
	require.Error(t, err)

	// 升级到 2.1.335 后，最低可用版本变成 2.1.330
	require.True(t, svc.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, true, "2.1.330"), account))
	require.False(t, svc.xmClaudeGateAllows(xmTestCtx(xmTestOtherKeyID, true, "2.1.329"), account))
}

func TestXMClaudeMinAllowedVersion(t *testing.T) {
	require.Equal(t, "2.1.328", xmClaudeMinAllowedVersion("2.1.333"))
	require.Equal(t, "2.2.0", xmClaudeMinAllowedVersion("2.2.3"), "不跨 major.minor，补丁号最低到 0")
	require.Equal(t, "2.1.0", xmClaudeMinAllowedVersion("2.1.5"))
	require.Equal(t, "weird", xmClaudeMinAllowedVersion("weird"), "解析不了就按原值比较")
}

func TestXMSameSeedMachineGivesEachAccountItsOwnDeviceID(t *testing.T) {
	svc := newXMTestGatewayService(nil, true, &xmAccountRepoStub{})
	gin.SetMode(gin.TestMode)
	body := xmTestCCBody("2.1.333", "claude-vscode", 1024)
	seed := func(account *Account) *XMClaudeFingerprint {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		c.Request.Header = xmTestCCHeaders(xmTestVSCodeUA, "MacOS")
		svc.xmMaybeSeedClaudeFingerprint(xmTestCtx(xmTestSeedKeyID, true, "2.1.333"), c, account, []byte(body))
		snap, ok := XMClaudeFingerprintFromAccount(account)
		require.True(t, ok)
		return snap
	}
	// 两个还没有 device_id 的账号，用同一台电脑、同一个 Claude Code 采集
	a, b := xmTestAccount(false), xmTestAccount(false)
	b.ID = 902
	delete(a.Extra, XMClaudeClientIDExtraKey)
	delete(b.Extra, XMClaudeClientIDExtraKey)
	snapA, snapB := seed(a), seed(b)
	require.Equal(t, snapA.UserAgent, snapB.UserAgent, "请求头身份来自同一个真实客户端")
	require.NotEqual(t, snapA.ClientID, snapB.ClientID, "device_id 每个账号各自一个")
	require.NotEqual(t, xmTestDeviceID, snapA.ClientID)
	require.NotEqual(t, xmTestDeviceID, snapB.ClientID)
	require.Equal(t, snapA.ClientID, XMClaudeAccountClientID(a), "生成的 device_id 落到账号上")
}

// ===== 出站回放 =====

func TestXMMimicRequestReplaysSnapshot(t *testing.T) {
	upstream := &xmRecordingUpstream{}
	svc := newXMTestGatewayService(upstream, true, &xmAccountRepoStub{})
	headers := http.Header{}
	headers.Set("User-Agent", "Python-urllib/3.14")
	body := `{"model":"claude-opus-5-5","max_tokens":64,"system":"Be terse.","messages":[{"role":"user","content":"hi"}]}`

	_, err := xmForward(t, svc, xmTestCtx(xmTestOtherKeyID, false, ""), xmTestAccount(true), headers, body)
	require.NoError(t, err)
	req, sent := upstream.lastMessages(t)

	require.Equal(t, xmTestVSCodeUA, getHeaderRaw(req.Header, "User-Agent"))
	require.Equal(t, "MacOS", getHeaderRaw(req.Header, "X-Stainless-OS"))
	require.Equal(t, "0.128.0", getHeaderRaw(req.Header, "X-Stainless-Package-Version"))
	require.Equal(t, "v26.12.1", getHeaderRaw(req.Header, "X-Stainless-Runtime-Version"))
	require.Equal(t, "cli", getHeaderRaw(req.Header, "x-app"))
	require.NotEmpty(t, getHeaderRaw(req.Header, "X-Claude-Code-Session-Id"), "快照里真实客户端带 session 头，伪装路径也补上")

	billing := gjson.GetBytes(sent, "system.0.text").String()
	require.Contains(t, billing, "cc_version=2.1.333.")
	require.Contains(t, billing, "cc_entrypoint=claude-vscode;")
	uid := ParseMetadataUserID(gjson.GetBytes(sent, "metadata.user_id").String())
	require.NotNil(t, uid)
	require.Equal(t, xmTestAccountClientID, uid.DeviceID)
	require.Equal(t, uid.SessionID, getHeaderRaw(req.Header, "X-Claude-Code-Session-Id"))
}

// 同一个账号先后收到 VSCode 请求和 Python-urllib 请求（usage 扣减打开，count_tokens 也会发），
// 所有出站请求的身份头必须一模一样，且不能再出现官方默认的 Linux / 0.94.0 / v24.3.0。
func TestXMVSCodeAndPythonShareOneIdentity(t *testing.T) {
	injectedUsageCountCache.Flush()
	injectedUsageDeltaCache.Flush()
	upstream := &xmRecordingUpstream{}
	svc := newXMTestGatewayService(upstream, true, &xmAccountRepoStub{})
	svc.cfg.Gateway.ClaudeOAuthUsageDeductInjection = true
	account := xmTestAccount(true)

	_, err := xmForward(t, svc, xmTestCtx(xmTestOtherKeyID, true, "2.1.333"), account,
		xmTestCCHeaders(xmTestVSCodeUA, "MacOS"), xmTestCCBody("2.1.333", "claude-vscode", 1024))
	require.NoError(t, err)

	pyHeaders := http.Header{}
	pyHeaders.Set("User-Agent", "Python-urllib/3.14")
	pyHeaders.Set("Content-Type", "application/json")
	pyBody := `{"model":"claude-opus-5-5","max_tokens":64,"system":"Be terse.","messages":[{"role":"user","content":"What is 2+2?"}]}`
	_, err = xmForward(t, svc, xmTestCtx(xmTestOtherKeyID, false, ""), account, pyHeaders, pyBody)
	require.NoError(t, err)

	identity := []string{
		"User-Agent", "X-Stainless-Lang", "X-Stainless-Package-Version", "X-Stainless-OS", "X-Stainless-Arch",
		"X-Stainless-Runtime", "X-Stainless-Runtime-Version", "X-Stainless-Timeout", "x-app",
	}
	want := map[string]string{"User-Agent": xmTestVSCodeUA}
	for k, v := range xmTestSnapshot().Headers {
		want[k] = v
	}

	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	var messages, counts int
	for i, req := range upstream.reqs {
		kind := "messages"
		if strings.Contains(req.URL.Path, "count_tokens") {
			kind = "count_tokens"
			counts++
		} else {
			messages++
			uid := ParseMetadataUserID(gjson.GetBytes(upstream.body[i], "metadata.user_id").String())
			require.NotNil(t, uid, "request %d", i)
			require.Equal(t, xmTestAccountClientID, uid.DeviceID, "request %d 的 device_id", i)
		}
		for _, h := range identity {
			require.Equal(t, want[h], getHeaderRaw(req.Header, h), "request %d (%s) header %s", i, kind, h)
		}
		for name, values := range req.Header {
			for _, v := range values {
				for _, bad := range []string{"Linux", "0.94.0", "v24.3.0", "Python-urllib"} {
					require.NotContains(t, v, bad, "request %d (%s) header %s", i, kind, name)
				}
			}
		}
	}
	require.Equal(t, 2, messages, "VSCode 和 Python 各一条 /v1/messages")
	require.Equal(t, 2, counts, "Python 请求触发的注入量测量（两次 count_tokens）也要统一身份")
}

func TestXMClaudeCodeRequestReplaysSnapshot(t *testing.T) {
	upstream := &xmRecordingUpstream{}
	svc := newXMTestGatewayService(upstream, true, &xmAccountRepoStub{})
	// 另一台机器上的 CLI（Linux、入口 cli），版本更高：出站仍统一成快照
	headers := xmTestCCHeaders("claude-cli/2.1.334 (external, cli)", "Linux")
	body := xmTestCCBody("2.1.334", "cli", 1024)

	_, err := xmForward(t, svc, xmTestCtx(xmTestOtherKeyID, true, "2.1.334"), xmTestAccount(true), headers, body)
	require.NoError(t, err)
	req, sent := upstream.lastMessages(t)
	require.Equal(t, xmTestVSCodeUA, getHeaderRaw(req.Header, "User-Agent"))
	require.Equal(t, "MacOS", getHeaderRaw(req.Header, "X-Stainless-OS"))
	billing := gjson.GetBytes(sent, "system.0.text").String()
	require.Contains(t, billing, "cc_version=2.1.333.")
	require.Contains(t, billing, "cc_entrypoint=claude-vscode;", "body 入口与快照 UA 对齐")
}

func TestXMNotReadyAccountRejectsMimic(t *testing.T) {
	upstream := &xmRecordingUpstream{}
	svc := newXMTestGatewayService(upstream, true, &xmAccountRepoStub{})
	headers := http.Header{}
	headers.Set("User-Agent", "Python-urllib/3.14")
	body := `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	_, err := xmForward(t, svc, xmTestCtx(xmTestSeedKeyID, false, ""), xmTestAccount(false), headers, body)
	require.True(t, errors.Is(err, ErrXMClaudeFingerprintNotReady), "got %v", err)
	require.Empty(t, upstream.reqs, "未就绪账号不能发伪装请求")
}

func TestXMSeedRequestOnNotReadyAccountSeedsAndForwards(t *testing.T) {
	upstream := &xmRecordingUpstream{}
	repo := &xmAccountRepoStub{}
	svc := newXMTestGatewayService(upstream, true, repo)
	account := xmTestAccount(false)
	_, err := xmForward(t, svc, xmTestCtx(xmTestSeedKeyID, true, "2.1.333"), account, xmTestCCHeaders(xmTestVSCodeUA, "MacOS"), xmTestCCBody("2.1.333", "claude-vscode", 1024))
	require.NoError(t, err)
	require.Len(t, repo.updates, 1)
	_, ok := XMClaudeFingerprintFromAccount(account)
	require.True(t, ok)
	req, sent := upstream.lastMessages(t)
	require.Equal(t, xmTestVSCodeUA, getHeaderRaw(req.Header, "User-Agent"))
	uid := ParseMetadataUserID(gjson.GetBytes(sent, "metadata.user_id").String())
	require.NotNil(t, uid)
	require.Equal(t, xmTestAccountClientID, uid.DeviceID, "种子电脑的 device_id 不出现在上游")
}

// 采集前种子 key 发来的探测请求（max_tokens=1，不能用来采集）照常转发，
// 请求头用真实客户端的，但 device_id 必须换成账号自己的。
func TestXMSeedProbeBeforeSnapshotHidesSeedMachineDeviceID(t *testing.T) {
	upstream := &xmRecordingUpstream{}
	repo := &xmAccountRepoStub{}
	svc := newXMTestGatewayService(upstream, true, repo)
	account := xmTestAccount(false)
	_, err := xmForward(t, svc, xmTestCtx(xmTestSeedKeyID, true, "2.1.333"), account, xmTestCCHeaders(xmTestVSCodeUA, "MacOS"), xmTestCCBody("2.1.333", "claude-vscode", 1))
	require.NoError(t, err)
	require.Zero(t, repo.updateCount(), "探测请求不写快照")
	_, ok := XMClaudeFingerprintFromAccount(account)
	require.False(t, ok)
	req, sent := upstream.lastMessages(t)
	require.Equal(t, xmTestVSCodeUA, getHeaderRaw(req.Header, "User-Agent"))
	require.Equal(t, "MacOS", getHeaderRaw(req.Header, "X-Stainless-OS"))
	uid := ParseMetadataUserID(gjson.GetBytes(sent, "metadata.user_id").String())
	require.NotNil(t, uid)
	require.Equal(t, xmTestAccountClientID, uid.DeviceID)
	require.NotContains(t, string(sent), xmTestDeviceID)
}

func TestXMGateOffKeepsOfficialBehavior(t *testing.T) {
	upstream := &xmRecordingUpstream{}
	svc := newXMTestGatewayService(upstream, false, &xmAccountRepoStub{})
	headers := http.Header{}
	headers.Set("User-Agent", "Python-urllib/3.14")
	body := `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	_, err := xmForward(t, svc, xmTestCtx(xmTestOtherKeyID, false, ""), xmTestAccount(true), headers, body)
	require.NoError(t, err)
	req, _ := upstream.lastMessages(t)
	require.Contains(t, getHeaderRaw(req.Header, "User-Agent"), "(external, cli)", "开关关闭时伪装路径仍是官方默认头")
	require.Equal(t, "Linux", getHeaderRaw(req.Header, "X-Stainless-OS"))
}

// ===== 账号测试链路 =====

func TestXMBuildClaudeOAuthTestRequest(t *testing.T) {
	svc := newXMTestGatewayService(nil, true, &xmAccountRepoStub{})
	req, err := svc.XMBuildClaudeOAuthTestRequest(context.Background(), xmTestAccount(true), "claude-sonnet-4-6", "oauth-token")
	require.NoError(t, err)
	require.Equal(t, xmTestVSCodeUA, getHeaderRaw(req.Header, "User-Agent"))
	require.Equal(t, "MacOS", getHeaderRaw(req.Header, "X-Stainless-OS"))
	body, _ := io.ReadAll(req.Body)
	billing := gjson.GetBytes(body, "system.0.text").String()
	require.Contains(t, billing, "cc_version=2.1.333.")
	require.Contains(t, billing, "cc_entrypoint=claude-vscode;")
	uid := ParseMetadataUserID(gjson.GetBytes(body, "metadata.user_id").String())
	require.NotNil(t, uid)
	require.Equal(t, xmTestAccountClientID, uid.DeviceID, "测试请求用账号固定的 device_id，不再每次随机")
	require.Equal(t, xmTestAccountUUID, uid.AccountUUID)

	_, err = svc.XMBuildClaudeOAuthTestRequest(context.Background(), xmTestAccount(false), "claude-sonnet-4-6", "oauth-token")
	require.ErrorIs(t, err, ErrXMClaudeFingerprintNotReady)
}

// ===== 后台字段保护 =====

func TestXMClaudeManagedExtraProtection(t *testing.T) {
	account := xmTestAccount(true)
	account.Extra[XMClaudeSeedGroupExtraKey] = float64(42)

	forged := map[string]any{
		XMClaudeFingerprintExtraKey: map[string]any{"user_agent": "evil"},
		XMClaudeSeedAPIKeyExtraKey:  float64(1),
		"foo":                       "bar",
	}
	out := xmPreserveClaudeManagedExtra(account, forged)
	require.Equal(t, "bar", out["foo"])
	require.Equal(t, float64(xmTestSeedKeyID), out[XMClaudeSeedAPIKeyExtraKey], "表单不能换种子 key")
	require.Equal(t, account.Extra[XMClaudeFingerprintExtraKey], out[XMClaudeFingerprintExtraKey], "表单不能伪造快照")

	stripped := xmStripClaudeManagedExtra(map[string]any{XMClaudeFingerprintExtraKey: 1, "foo": 1})
	require.NotContains(t, stripped, XMClaudeFingerprintExtraKey)

	require.Equal(t, []int64{1, 2, 42}, xmKeepClaudeSeedGroup(account, []int64{1, 2}))
	require.Equal(t, []int64{42, 1}, xmKeepClaudeSeedGroup(account, []int64{42, 1}))
	require.Equal(t, []int64{1}, xmKeepClaudeSeedGroup(xmTestAccount(false), []int64{1}))
}

// ===== usage 扣减的固定差值 key =====

func TestInjectedUsageDeltaKeyStableAcrossConversations(t *testing.T) {
	up := func(client string) []byte {
		b := []byte(client)
		return rewriteSystemForNonClaudeCodeWithPromptBlocks(b, gjson.GetBytes(b, "system").Value(), "", "")
	}
	key := func(client string) string {
		k, err := injectedUsageDeltaKey([]byte(client), up(client), "claude-sonnet-4-6")
		require.NoError(t, err)
		return k
	}

	moved1 := `{"model":"m","system":"Be terse.","messages":[{"role":"user","content":"What is the weather in Paris?"}]}`
	moved2 := `{"model":"m","system":"You are a pirate. Answer like one.","messages":[{"role":"user","content":"Tell me a joke"},{"role":"assistant","content":"no"},{"role":"user","content":"please"}]}`
	require.Equal(t, key(moved1), key(moved2), "客户端 system 被挪进固定外壳：与对话内容、system 内容都无关")

	none1 := `{"model":"m","messages":[{"role":"user","content":"Hi"}]}`
	none2 := `{"model":"m","messages":[{"role":"user","content":"Explain quantum entanglement"}]}`
	require.Equal(t, key(none1), key(none2))
	require.NotEqual(t, key(none1), key(moved1), "有无 system 是不同形态")

	k2, err := injectedUsageDeltaKey([]byte(none1), up(none1), "claude-opus-5-5")
	require.NoError(t, err)
	require.NotEqual(t, key(none1), k2, "不同模型分开测")

	dropped1 := `{"model":"m","system":"You are Claude Code, Anthropic's official CLI for Claude.\nExtra A","messages":[{"role":"user","content":"Hi"}]}`
	dropped2 := `{"model":"m","system":"You are Claude Code, Anthropic's official CLI for Claude.\nExtra B","messages":[{"role":"user","content":"Hi"}]}`
	require.NotEqual(t, key(dropped1), key(dropped2), "被整体替换的 system 内容会影响差值")

	var tools []string
	for i := 0; i < 7; i++ {
		tools = append(tools, fmt.Sprintf(`{"name":"tool_%d","input_schema":{"type":"object"}}`, i))
	}
	withTools := `{"model":"m","tools":[` + strings.Join(tools, ",") + `],"messages":[{"role":"user","content":"Hi"}]}`
	upTools := applyToolNameRewriteToBody(up(withTools), buildToolNameRewriteFromBody([]byte(withTools)))
	kt, err := injectedUsageDeltaKey([]byte(withTools), upTools, "claude-sonnet-4-6")
	require.NoError(t, err)
	require.NotEqual(t, key(none1), kt, "工具动态改名带来的差值单独测")
}

// ===== 没有 account_uuid 的账号 =====

// 官方的 user_id 改写在账号没有 account_uuid 时整体跳过。指纹门控打开后这类账号也要换成
// 账号自己的 device_id，否则客户端（包括种子电脑）的真实 device_id 会原样发往上游。
func TestXMRewritesDeviceIDWithoutAccountUUID(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ready bool
		keyID int64
	}{
		{"snapshot ready, ordinary key", true, xmTestOtherKeyID},
		{"not ready, seed key", false, xmTestSeedKeyID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &xmRecordingUpstream{}
			svc := newXMTestGatewayService(upstream, true, &xmAccountRepoStub{})
			account := xmTestAccount(tc.ready)
			delete(account.Extra, "account_uuid")

			_, err := xmForward(t, svc, xmTestCtx(tc.keyID, true, "2.1.333"), account,
				xmTestCCHeaders(xmTestVSCodeUA, "MacOS"), xmTestCCBody("2.1.333", "claude-vscode", 1024))
			require.NoError(t, err)

			req, sent := upstream.lastMessages(t)
			uid := ParseMetadataUserID(gjson.GetBytes(sent, "metadata.user_id").String())
			require.NotNil(t, uid)
			require.Equal(t, xmTestAccountClientID, uid.DeviceID)
			require.Empty(t, uid.AccountUUID)
			require.NotEqual(t, xmTestSessionID, uid.SessionID, "session 也按账号重新哈希，和有 account_uuid 的账号同一套规则")
			require.Equal(t, uid.SessionID, getHeaderRaw(req.Header, "X-Claude-Code-Session-Id"))
			require.NotContains(t, string(sent), xmTestDeviceID)
		})
	}

	// 开关关闭时保持官方行为：没有 account_uuid 就不改写
	upstream := &xmRecordingUpstream{}
	svc := newXMTestGatewayService(upstream, false, &xmAccountRepoStub{})
	account := xmTestAccount(true)
	delete(account.Extra, "account_uuid")
	_, err := xmForward(t, svc, xmTestCtx(xmTestOtherKeyID, true, "2.1.333"), account,
		xmTestCCHeaders(xmTestVSCodeUA, "MacOS"), xmTestCCBody("2.1.333", "claude-vscode", 1024))
	require.NoError(t, err)
	_, sent := upstream.lastMessages(t)
	require.Contains(t, string(sent), xmTestDeviceID)
}

// ===== /api/oauth/* 链路的 UA =====

type xmUsageFetcherStub struct {
	opts *ClaudeUsageFetchOptions
}

func (f *xmUsageFetcherStub) FetchUsage(context.Context, string, string) (*ClaudeUsageResponse, error) {
	return &ClaudeUsageResponse{}, nil
}

func (f *xmUsageFetcherStub) FetchUsageWithOptions(_ context.Context, opts *ClaudeUsageFetchOptions) (*ClaudeUsageResponse, error) {
	f.opts = opts
	return &ClaudeUsageResponse{}, nil
}

// 用量查询和重置额度打的是同一个 /api/oauth/usage，门控打开后两边都用 claude-code/<快照版本>。
func TestXMOAuthUsageAndResetCreditsShareUserAgent(t *testing.T) {
	xmClaudeFingerprintGateGlobal.Store(true)
	t.Cleanup(func() { xmClaudeFingerprintGateGlobal.Store(false) })
	const want = "claude-code/2.1.333"

	fetcher := &xmUsageFetcherStub{}
	usage := &AccountUsageService{usageFetcher: fetcher}
	_, err := usage.fetchOAuthUsageRaw(context.Background(), xmTestAccount(true))
	require.NoError(t, err)
	require.NotNil(t, fetcher.opts)
	require.Equal(t, want, fetcher.opts.Fingerprint.UserAgent)

	fetcher.opts = nil
	_, err = usage.fetchOAuthUsageRaw(context.Background(), xmTestAccount(false))
	require.ErrorIs(t, err, ErrXMClaudeFingerprintNotReady)
	require.Nil(t, fetcher.opts, "快照未就绪时不发用量查询")

	cfg := &config.Config{Gateway: config.GatewayConfig{ClaudeOAuthFingerprintGate: true}}
	reset := &ClaudeResetCreditService{settings: NewSettingService(&settingRepoStub{values: map[string]string{}}, cfg)}
	req := httptest.NewRequest(http.MethodGet, claudeResetUsageURL, nil)
	reset.headers(xmWithClaudeResetAccount(context.Background(), xmTestAccount(true)), req, "oauth-token")
	require.Equal(t, want, req.Header.Get("User-Agent"))
	require.Equal(t, "cli", req.Header.Get("x-app"), "其余请求头保持官方原样")
	require.Error(t, reset.xmCheckResetFingerprint(xmTestAccount(false)), "快照未就绪时不发重置相关请求")

	// 开关关闭：重置额度保持官方 UA
	off := &ClaudeResetCreditService{settings: NewSettingService(&settingRepoStub{values: map[string]string{}}, &config.Config{})}
	req = httptest.NewRequest(http.MethodGet, claudeResetUsageURL, nil)
	off.headers(xmWithClaudeResetAccount(context.Background(), xmTestAccount(true)), req, "oauth-token")
	require.Contains(t, req.Header.Get("User-Agent"), "claude-cli/")
	require.NoError(t, off.xmCheckResetFingerprint(xmTestAccount(false)))
}
