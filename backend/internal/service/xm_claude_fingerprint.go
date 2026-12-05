package service

// Claude OAuth 账号指纹快照（xm 补丁，开关 gateway.claude_oauth_fingerprint_gate）。
//
// 背景：官方实现里账号指纹是"谁先来谁定、只升不降"的 Redis 缓存，伪装路径、账号测试、
// 模型同步又各自用写死的 Linux/0.94.0 默认头，同一个 OAuth 账号在上游看来会同时出现
// 好几台设备；任何脚本只要伪造 claude-cli UA 就能把账号指纹改掉。
//
// 这里改成：
//   - 每个 Claude OAuth/SetupToken 账号创建时配一个种子 API key（专属分组里只有这个账号，
//     创建后不再变动，见 xm_claude_seed_key.go）。
//   - 只有"种子 key + 通过严格校验的真实 Claude Code 请求"才能采集账号指纹快照，快照整份
//     保存在 accounts.extra（UA、stainless 头、x-app、cc_entrypoint、是否带 session 头）。
//     device_id 不取种子电脑的，每个账号用自己随机生成的一个（XMClaudeClientIDExtraKey）。
//   - 首次采集是自动的。之后种子 key 的客户端升级，快照不会自动跟着升，新版本只记为待升级
//     （XMClaudeFingerprintPendingExtraKey），由管理员在后台面板手动升级、整份替换。
//   - 开关打开后：
//       * 快照未就绪的账号只接受自己种子 key 的 Claude Code 请求（请求头用客户端自己的，
//         device_id 换成账号的）；
//       * 快照就绪后，所有出站请求（CC 路径、伪装路径、count_tokens、账号测试、模型同步、
//         用量查询、重置额度）统一回放快照；
//       * Claude Code 客户端最多比快照落后 xmClaudeMaxPatchLag 个补丁版本，再旧的拒绝。
//   - 开关关闭时行为与官方一致，但种子 key 照常创建、快照照常采集，方便先采集再开开关。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// XMClaudeFingerprintExtraKey 账号指纹快照（JSON 对象），只能由种子 key 的真实 CC 请求写入。
	XMClaudeFingerprintExtraKey = "xm_cc_fingerprint"
	// XMClaudeSeedAPIKeyExtraKey 种子 API key 的 ID，创建后不变。
	XMClaudeSeedAPIKeyExtraKey = "xm_cc_seed_api_key_id"
	// XMClaudeSeedGroupExtraKey 种子分组的 ID（分组里只有本账号）。
	XMClaudeSeedGroupExtraKey = "xm_cc_seed_group_id"
	// XMClaudeClientIDExtraKey 账号自己的 device_id（64 位 hex，建种子 key 时随机生成，之后不变）。
	// 不用种子客户端的真实 device_id：同一台电脑给多个账号做种子时，所有账号会共用一个
	// device_id，在上游看来就是一台设备轮换登录多个账号。
	XMClaudeClientIDExtraKey = "xm_cc_client_id"
	// XMClaudeFingerprintPendingExtraKey 种子 key 的客户端升级后看到的新版本候选快照。
	// 已有快照不会自动升级（否则种子机一自动更新，其他还在旧版的用户立刻被拒），
	// 只记在这里，由管理员在后台"Claude 指纹"面板里手动升级。
	XMClaudeFingerprintPendingExtraKey = "xm_cc_fingerprint_pending"

	// xmClaudeMaxPatchLag Claude Code 客户端最多可以比快照落后几个补丁版本（同 major.minor）。
	xmClaudeMaxPatchLag = 5
)

// ErrXMClaudeFingerprintNotReady 账号还没有从种子 key 采集到指纹快照。
var ErrXMClaudeFingerprintNotReady = errors.New("claude oauth account fingerprint not ready: send one real Claude Code request with this account's seed API key first")

// xmClaudeSnapshotRequiredHeaders 采集时必须齐全、出站时原样回放的请求头。
var xmClaudeSnapshotRequiredHeaders = []string{
	"X-Stainless-Lang",
	"X-Stainless-Package-Version",
	"X-Stainless-OS",
	"X-Stainless-Arch",
	"X-Stainless-Runtime",
	"X-Stainless-Runtime-Version",
	"x-app",
}

// xmClaudeSnapshotOptionalHeaders 有就记录并回放，没有不影响采集。
var xmClaudeSnapshotOptionalHeaders = []string{
	"X-Stainless-Timeout",
}

var (
	xmClaudeCLIUARe          = regexp.MustCompile(`^claude-cli/(\d+\.\d+\.\d+)(?:\s|$)`)
	xmBillingCCVersionRe     = regexp.MustCompile(`cc_version=(\d+\.\d+\.\d+)`)
	xmBillingEntrypointRe    = regexp.MustCompile(`cc_entrypoint=([^;\s]+)`)
	xmHex64Re                = regexp.MustCompile(`^[0-9a-f]{64}$`)
	xmBillingEntrypointRepRe = regexp.MustCompile(`cc_entrypoint=[^;\s]+`)
)

// XMClaudeFingerprint 账号指纹快照：全部取自同一个真实 Claude Code 请求。
type XMClaudeFingerprint struct {
	ClientID       string            `json:"client_id"`
	UserAgent      string            `json:"user_agent"`
	Version        string            `json:"version"`
	Entrypoint     string            `json:"entrypoint"`
	Headers        map[string]string `json:"headers"`
	AnthropicBeta  string            `json:"anthropic_beta,omitempty"`
	SessionHeader  bool              `json:"session_header"`
	SeededAt       int64             `json:"seeded_at"`
	SeededAPIKeyID int64             `json:"seeded_api_key_id"`
	SeededIP       string            `json:"seeded_ip,omitempty"`
}

func (fp *XMClaudeFingerprint) valid() bool {
	return fp != nil && fp.ClientID != "" && fp.UserAgent != "" && fp.Version != "" && fp.Entrypoint != ""
}

// toFingerprint 转成官方 Fingerprint，供 ApplyFingerprint / RewriteUserID 等既有逻辑复用。
func (fp *XMClaudeFingerprint) toFingerprint() *Fingerprint {
	if fp == nil {
		return nil
	}
	return &Fingerprint{
		ClientID:                fp.ClientID,
		UserAgent:               fp.UserAgent,
		StainlessLang:           fp.Headers["X-Stainless-Lang"],
		StainlessPackageVersion: fp.Headers["X-Stainless-Package-Version"],
		StainlessOS:             fp.Headers["X-Stainless-OS"],
		StainlessArch:           fp.Headers["X-Stainless-Arch"],
		StainlessRuntime:        fp.Headers["X-Stainless-Runtime"],
		StainlessRuntimeVersion: fp.Headers["X-Stainless-Runtime-Version"],
		UpdatedAt:               fp.SeededAt,
	}
}

func (fp *XMClaudeFingerprint) toExtraValue() map[string]any {
	raw, err := json.Marshal(fp)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// ===== 开关与账号读取 =====

func xmClaudeFingerprintGateEnabled(cfg *config.Config) bool {
	return cfg != nil && cfg.Gateway.ClaudeOAuthFingerprintGate
}

// xmClaudeFingerprintGated 开关打开且账号是 Claude OAuth/SetupToken 时才受快照约束。
func xmClaudeFingerprintGated(cfg *config.Config, account *Account) bool {
	return xmClaudeFingerprintGateEnabled(cfg) && account != nil && account.IsAnthropicOAuthOrSetupToken()
}

// XMClaudeFingerprintFromAccount 解析账号上的快照；不存在或字段不全时返回 (nil, false)。
func XMClaudeFingerprintFromAccount(account *Account) (*XMClaudeFingerprint, bool) {
	return xmClaudeFingerprintFromExtra(account, XMClaudeFingerprintExtraKey)
}

// XMClaudePendingFingerprintFromAccount 解析待升级的候选快照（见 XMClaudeFingerprintPendingExtraKey）。
func XMClaudePendingFingerprintFromAccount(account *Account) (*XMClaudeFingerprint, bool) {
	return xmClaudeFingerprintFromExtra(account, XMClaudeFingerprintPendingExtraKey)
}

func xmClaudeFingerprintFromExtra(account *Account, key string) (*XMClaudeFingerprint, bool) {
	if account == nil || account.Extra == nil {
		return nil, false
	}
	v, ok := account.Extra[key]
	if !ok || v == nil {
		return nil, false
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var fp XMClaudeFingerprint
	if err := json.Unmarshal(raw, &fp); err != nil || !fp.valid() {
		return nil, false
	}
	return &fp, true
}

// xmClaudeSnapshotVersion 调度热路径用：只读版本号，不做整份 JSON 往返。
func xmClaudeSnapshotVersion(account *Account) (string, bool) {
	if account == nil || account.Extra == nil {
		return "", false
	}
	m, ok := account.Extra[XMClaudeFingerprintExtraKey].(map[string]any)
	if !ok {
		fp, ok := XMClaudeFingerprintFromAccount(account)
		if !ok {
			return "", false
		}
		return fp.Version, true
	}
	version, _ := m["version"].(string)
	ua, _ := m["user_agent"].(string)
	clientID, _ := m["client_id"].(string)
	entrypoint, _ := m["entrypoint"].(string)
	if version == "" || ua == "" || clientID == "" || entrypoint == "" {
		return "", false
	}
	return version, true
}

// XMClaudeSeedAPIKeyID 账号的种子 key ID，没有时返回 0。
func XMClaudeSeedAPIKeyID(account *Account) int64 {
	if account == nil {
		return 0
	}
	return xmExtraInt64(account.Extra, XMClaudeSeedAPIKeyExtraKey)
}

// XMClaudeSeedGroupID 账号的种子分组 ID，没有时返回 0。
func XMClaudeSeedGroupID(account *Account) int64 {
	if account == nil {
		return 0
	}
	return xmExtraInt64(account.Extra, XMClaudeSeedGroupExtraKey)
}

func xmExtraInt64(extra map[string]any, key string) int64 {
	if extra == nil {
		return 0
	}
	switch v := extra[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n
	}
	return 0
}

// ===== 请求身份（handler 写入，调度门控读取）=====

type xmGatewayRequestIdentityKey struct{}

type xmGatewayRequestIdentity struct {
	APIKeyID int64
	ClientIP string
	trace    *xmClaudeGateTrace
}

// xmClaudeGateTrace 记录门控在本次选号中拒绝账号的原因，选号失败时给出明确提示。
type xmClaudeGateTrace struct {
	mu            sync.Mutex
	notReady      int
	versionTooOld int
	needVersion   string
	clientVersion string
}

// WithXMGatewayRequestIdentity 把 API key ID 与客户端 IP 写进请求 context。
func WithXMGatewayRequestIdentity(ctx context.Context, apiKeyID int64, clientIP string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, xmGatewayRequestIdentityKey{}, &xmGatewayRequestIdentity{
		APIKeyID: apiKeyID,
		ClientIP: clientIP,
		trace:    &xmClaudeGateTrace{},
	})
}

func xmGatewayRequestIdentityFromContext(ctx context.Context) *xmGatewayRequestIdentity {
	if ctx == nil {
		return nil
	}
	id, _ := ctx.Value(xmGatewayRequestIdentityKey{}).(*xmGatewayRequestIdentity)
	return id
}

func (t *xmClaudeGateTrace) recordNotReady() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.notReady++
	t.mu.Unlock()
}

func (t *xmClaudeGateTrace) recordVersionTooOld(need, have string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.versionTooOld++
	// 记最低的那个要求版本：升到它就至少有一个账号可用。
	if t.needVersion == "" || CompareVersions(need, t.needVersion) < 0 {
		t.needVersion = need
	}
	t.clientVersion = have
	t.mu.Unlock()
}

// XMClaudeGateVersionRejection 本次选号是否因客户端版本低于账号快照而被拒绝。
func XMClaudeGateVersionRejection(ctx context.Context) (need, have string, rejected bool) {
	id := xmGatewayRequestIdentityFromContext(ctx)
	if id == nil || id.trace == nil {
		return "", "", false
	}
	id.trace.mu.Lock()
	defer id.trace.mu.Unlock()
	if id.trace.versionTooOld == 0 {
		return "", "", false
	}
	return id.trace.needVersion, id.trace.clientVersion, true
}

// xmWrapGateSelectionError 选号失败时把门控拒绝原因拼进错误信息。
func xmWrapGateSelectionError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	id := xmGatewayRequestIdentityFromContext(ctx)
	if id == nil || id.trace == nil {
		return err
	}
	id.trace.mu.Lock()
	notReady, tooOld, need, have := id.trace.notReady, id.trace.versionTooOld, id.trace.needVersion, id.trace.clientVersion
	id.trace.mu.Unlock()
	switch {
	case tooOld > 0:
		return fmt.Errorf("%w; Claude Code %s is too old for this account's fingerprint, please upgrade to %s or newer", err, have, need)
	case notReady > 0:
		return fmt.Errorf("%w; %d Claude OAuth account(s) have no fingerprint yet (waiting for a real Claude Code request with the account's seed API key)", err, notReady)
	}
	return err
}

// ===== 调度门控 =====

// xmClaudeGateAllows 调度时判断账号能否服务本次请求（开关关闭或非 Claude OAuth 账号恒为 true）。
//
//   - 快照未就绪：只放行本账号种子 key 发来的 Claude Code 请求；
//   - 快照就绪：Claude Code 请求的版本最多比快照落后 xmClaudeMaxPatchLag 个补丁版本
//     （见 xmClaudeMinAllowedVersion），非 CC（伪装路径）放行。
//
// 注意：选号阶段传进来的是调度缓存里的精简账号，extra 只有 repository.filterSchedulerExtra
// 白名单里的键。这里读的 XMClaudeFingerprintExtraKey / XMClaudeSeedAPIKeyExtraKey 必须在白名单里。
func (s *GatewayService) xmClaudeGateAllows(ctx context.Context, account *Account) bool {
	if !xmClaudeFingerprintGated(s.cfg, account) {
		return true
	}
	id := xmGatewayRequestIdentityFromContext(ctx)
	var trace *xmClaudeGateTrace
	if id != nil {
		trace = id.trace
	}
	isCC := IsClaudeCodeClient(ctx)
	snapVersion, ready := xmClaudeSnapshotVersion(account)
	if !ready {
		seedID := XMClaudeSeedAPIKeyID(account)
		if isCC && id != nil && seedID > 0 && id.APIKeyID == seedID {
			return true
		}
		trace.recordNotReady()
		return false
	}
	if isCC {
		clientVersion := GetClaudeCodeVersion(ctx)
		if minVersion := xmClaudeMinAllowedVersion(snapVersion); clientVersion != "" && CompareVersions(clientVersion, minVersion) < 0 {
			trace.recordVersionTooOld(minVersion, clientVersion)
			return false
		}
	}
	return true
}

// xmClaudeMinAllowedVersion 快照版本对应的最低可用客户端版本：同 major.minor，补丁号最多落后
// xmClaudeMaxPatchLag（2.1.333 → 2.1.328）。major.minor 更低的客户端一律低于这个下限。
func xmClaudeMinAllowedVersion(snapVersion string) string {
	parts := strings.Split(strings.TrimSpace(snapVersion), ".")
	if len(parts) != 3 {
		return snapVersion
	}
	patch, err := strconv.Atoi(parts[2])
	if err != nil {
		return snapVersion
	}
	return fmt.Sprintf("%s.%s.%d", parts[0], parts[1], max(patch-xmClaudeMaxPatchLag, 0))
}

// xmRewriteUserIDWithMasking 同 identityService.RewriteUserIDWithMasking。官方实现在账号没有
// account_uuid 时整体跳过改写，客户端真实的 device_id 会原样发往上游；指纹门控打开时
// 先把 device_id / session 换成账号自己的，再交给官方函数做会话伪装。
func (s *GatewayService) xmRewriteUserIDWithMasking(ctx context.Context, body []byte, account *Account, accountUUID, clientID, fingerprintUA string) ([]byte, error) {
	if accountUUID == "" && xmClaudeFingerprintGated(s.cfg, account) {
		body = xmRewriteUserIDWithoutAccountUUID(body, account.ID, clientID, fingerprintUA)
	}
	return s.identityService.RewriteUserIDWithMasking(ctx, body, account, accountUUID, clientID, fingerprintUA)
}

// xmRewriteUserIDWithoutAccountUUID 与 IdentityService.RewriteUserID 同一套规则
// （device_id 换成账号的、session 按账号重新哈希），只是 account_uuid 留空。
func xmRewriteUserIDWithoutAccountUUID(body []byte, accountID int64, clientID, fingerprintUA string) []byte {
	if len(body) == 0 || clientID == "" {
		return body
	}
	userID := gjson.GetBytes(body, "metadata.user_id")
	if userID.Type != gjson.String || userID.String() == "" {
		return body
	}
	parsed := ParseMetadataUserID(userID.String())
	if parsed == nil {
		return body
	}
	session := generateUUIDFromSeed(fmt.Sprintf("%d::%s", accountID, parsed.SessionID))
	next := FormatMetadataUserID(clientID, "", session, ExtractCLIVersion(fingerprintUA))
	if next == userID.String() {
		return body
	}
	out, err := sjson.SetBytes(body, "metadata.user_id", next)
	if err != nil {
		return body
	}
	return out
}

// ===== 指纹解析（替代 identityService.GetOrCreateFingerprint 的调用点）=====

// xmResolveOAuthFingerprint 返回本次出站请求要用的账号指纹。
//
//	开关关闭：沿用官方 GetOrCreateFingerprint（需要 c 提供请求头，c 为 nil 时返回 nil, nil），
//	          外面包一层只接受 claude-cli 的保护（xm_claude_fingerprint_ua_guard.go）。
//	开关打开 + 快照就绪：返回快照（只读，任何请求都不会改写它）。
//	开关打开 + 未就绪 + 本账号种子 key 的 CC 请求：返回 nil, nil —— 原样使用真实客户端身份。
//	其他：ErrXMClaudeFingerprintNotReady。
func (s *GatewayService) xmResolveOAuthFingerprint(ctx context.Context, account *Account, clientHeaders http.Header) (*Fingerprint, error) {
	if !xmClaudeFingerprintGated(s.cfg, account) {
		if s.identityService == nil || clientHeaders == nil {
			return nil, nil
		}
		return s.xmGetOrCreateClaudeCLIFingerprint(ctx, account.ID, clientHeaders)
	}
	if snap, ok := XMClaudeFingerprintFromAccount(account); ok {
		return snap.toFingerprint(), nil
	}
	if xmIsSeedClaudeCodeRequest(ctx, account) {
		// 采集前：请求头原样用真实客户端的，只把 device_id 换成本账号自己的，
		// 不让种子电脑的真实 device_id 出现在上游。
		return xmSeedPassthroughFingerprint(clientHeaders, s.xmEnsureAccountClientID(ctx, account)), nil
	}
	return nil, ErrXMClaudeFingerprintNotReady
}

// XMClaudeAccountClientID 账号自己的 device_id，没有时返回空串。
func XMClaudeAccountClientID(account *Account) string {
	if account == nil || account.Extra == nil {
		return ""
	}
	id, _ := account.Extra[XMClaudeClientIDExtraKey].(string)
	id = strings.ToLower(strings.TrimSpace(id))
	if !xmHex64Re.MatchString(id) {
		return ""
	}
	return id
}

var xmClaudeClientIDMu sync.Mutex

// xmEnsureAccountClientID 取账号 device_id，缺失时（种子 key 是本补丁之前建的等情况）生成并落库。
func (s *GatewayService) xmEnsureAccountClientID(ctx context.Context, account *Account) string {
	if id := XMClaudeAccountClientID(account); id != "" {
		return id
	}
	xmClaudeClientIDMu.Lock()
	defer xmClaudeClientIDMu.Unlock()
	if s.accountRepo != nil {
		if fresh, err := s.accountRepo.GetByID(ctx, account.ID); err == nil && fresh != nil {
			if id := XMClaudeAccountClientID(fresh); id != "" {
				xmSetAccountExtra(account, XMClaudeClientIDExtraKey, id)
				return id
			}
		}
	}
	id := generateClientID()
	if s.accountRepo != nil {
		if err := s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{XMClaudeClientIDExtraKey: id}); err != nil {
			logger.LegacyPrintf("service.xm_fingerprint", "account %d: persist client id failed: %v", account.ID, err)
		}
	}
	xmSetAccountExtra(account, XMClaudeClientIDExtraKey, id)
	return id
}

// xmSetAccountExtra 写时复制：不在可能被别处读取的原 map 上原地写。
func xmSetAccountExtra(account *Account, key string, value any) {
	next := make(map[string]any, len(account.Extra)+1)
	for k, v := range account.Extra {
		next[k] = v
	}
	next[key] = value
	account.Extra = next
}

// xmSeedPassthroughFingerprint 采集前种子请求用的身份：真实客户端的请求头 + 账号自己的 device_id。
func xmSeedPassthroughFingerprint(headers http.Header, clientID string) *Fingerprint {
	if headers == nil {
		headers = http.Header{}
	}
	return &Fingerprint{
		ClientID:                clientID,
		UserAgent:               strings.TrimSpace(headers.Get("User-Agent")),
		StainlessLang:           getHeaderRaw(headers, "X-Stainless-Lang"),
		StainlessPackageVersion: getHeaderRaw(headers, "X-Stainless-Package-Version"),
		StainlessOS:             getHeaderRaw(headers, "X-Stainless-OS"),
		StainlessArch:           getHeaderRaw(headers, "X-Stainless-Arch"),
		StainlessRuntime:        getHeaderRaw(headers, "X-Stainless-Runtime"),
		StainlessRuntimeVersion: getHeaderRaw(headers, "X-Stainless-Runtime-Version"),
	}
}

func xmIsSeedClaudeCodeRequest(ctx context.Context, account *Account) bool {
	id := xmGatewayRequestIdentityFromContext(ctx)
	seedID := XMClaudeSeedAPIKeyID(account)
	return id != nil && seedID > 0 && id.APIKeyID == seedID && IsClaudeCodeClient(ctx)
}

func xmGinRequestHeaders(c *gin.Context) http.Header {
	if c == nil || c.Request == nil {
		return nil
	}
	return c.Request.Header
}

// xmMimicUserAgent 伪装路径的 User-Agent：快照就绪时用快照 UA，否则官方默认值。
func (s *GatewayService) xmMimicUserAgent(account *Account) string {
	if xmClaudeFingerprintGated(s.cfg, account) {
		if snap, ok := XMClaudeFingerprintFromAccount(account); ok {
			return snap.UserAgent
		}
	}
	return claude.DefaultUserAgent()
}

// xmApplyClaudeSnapshotToBody 把 billing header 的 cc_version / cc_entrypoint 对齐快照。
// CC 路径客户端自己的入口（cli / claude-vscode）可能与快照不同；伪装路径固定写的是 cli。
func (s *GatewayService) xmApplyClaudeSnapshotToBody(account *Account, body []byte) []byte {
	if !xmClaudeFingerprintGated(s.cfg, account) {
		return body
	}
	snap, ok := XMClaudeFingerprintFromAccount(account)
	if !ok {
		return body
	}
	body = syncBillingHeaderVersion(body, snap.UserAgent)
	return xmSyncBillingEntrypoint(body, snap.Entrypoint)
}

func xmSyncBillingEntrypoint(body []byte, entrypoint string) []byte {
	if entrypoint == "" {
		return body
	}
	system := gjson.GetBytes(body, "system")
	if !system.IsArray() {
		return body
	}
	replacement := "cc_entrypoint=" + entrypoint
	idx := 0
	system.ForEach(func(_, item gjson.Result) bool {
		text := item.Get("text")
		if text.Type == gjson.String && strings.HasPrefix(text.String(), claudeCodeBillingHeaderPrefix) {
			next := xmBillingEntrypointRepRe.ReplaceAllString(text.String(), replacement)
			if next != text.String() {
				if updated, err := sjson.SetBytes(body, fmt.Sprintf("system.%d.text", idx), next); err == nil {
					body = updated
				}
			}
		}
		idx++
		return true
	})
	return body
}

// xmApplyClaudeSnapshotHeaders 出站请求头最后一步：UA、stainless、x-app 回放快照，
// 快照里真实客户端带了 X-Claude-Code-Session-Id 时伪装路径也补上（取 metadata 里的 session）。
func (s *GatewayService) xmApplyClaudeSnapshotHeaders(req *http.Request, account *Account, body []byte) {
	if req == nil || !xmClaudeFingerprintGated(s.cfg, account) {
		return
	}
	snap, ok := XMClaudeFingerprintFromAccount(account)
	if !ok {
		return
	}
	setHeaderRaw(req.Header, "User-Agent", snap.UserAgent)
	for key, value := range snap.Headers {
		if value != "" {
			setHeaderRaw(req.Header, resolveWireCasing(key), value)
		}
	}
	if snap.SessionHeader && getHeaderRaw(req.Header, "X-Claude-Code-Session-Id") == "" {
		if parsed := ParseMetadataUserID(gjson.GetBytes(body, "metadata.user_id").String()); parsed != nil && parsed.SessionID != "" {
			setHeaderRaw(req.Header, "X-Claude-Code-Session-Id", parsed.SessionID)
		}
	}
}

// ===== 采集 =====

// xmBuildClaudeFingerprintFromRequest 从一个真实 Claude Code 请求构造快照。
// 不满足条件时返回 nil 和原因（只用于日志）。
func xmBuildClaudeFingerprintFromRequest(headers http.Header, body []byte) (*XMClaudeFingerprint, string) {
	ua := strings.TrimSpace(headers.Get("User-Agent"))
	m := xmClaudeCLIUARe.FindStringSubmatch(ua)
	if m == nil {
		return nil, "user-agent is not claude-cli/x.y.z"
	}
	version := m[1]
	if !claude.IsSupportedCLIVersion(version) {
		return nil, "unsupported claude-cli version " + version
	}
	if mt := gjson.GetBytes(body, "max_tokens"); mt.Exists() && mt.Int() == 1 {
		return nil, "max_tokens=1 probe request"
	}

	snapHeaders := make(map[string]string, len(xmClaudeSnapshotRequiredHeaders)+len(xmClaudeSnapshotOptionalHeaders))
	for _, key := range xmClaudeSnapshotRequiredHeaders {
		v := strings.TrimSpace(getHeaderRaw(headers, key))
		if v == "" {
			return nil, "missing header " + key
		}
		snapHeaders[key] = v
	}
	for _, key := range xmClaudeSnapshotOptionalHeaders {
		if v := strings.TrimSpace(getHeaderRaw(headers, key)); v != "" {
			snapHeaders[key] = v
		}
	}

	billing := ""
	gjson.GetBytes(body, "system").ForEach(func(_, item gjson.Result) bool {
		if text := item.Get("text").String(); strings.HasPrefix(text, claudeCodeBillingHeaderPrefix) {
			billing = text
			return false
		}
		return true
	})
	if billing == "" {
		return nil, "no billing header block in system"
	}
	vm := xmBillingCCVersionRe.FindStringSubmatch(billing)
	if vm == nil || vm[1] != version {
		return nil, "billing cc_version does not match user-agent version"
	}
	em := xmBillingEntrypointRe.FindStringSubmatch(billing)
	if em == nil {
		return nil, "billing header has no cc_entrypoint"
	}

	if ParseMetadataUserID(gjson.GetBytes(body, "metadata.user_id").String()) == nil {
		return nil, "metadata.user_id is not in Claude Code format"
	}

	// ClientID 由调用方填账号自己的 device_id，不取种子客户端的（见 XMClaudeClientIDExtraKey）。
	return &XMClaudeFingerprint{
		UserAgent:     ua,
		Version:       version,
		Entrypoint:    em[1],
		Headers:       snapHeaders,
		AnthropicBeta: strings.TrimSpace(getHeaderRaw(headers, "anthropic-beta")),
		SessionHeader: getHeaderRaw(headers, "X-Claude-Code-Session-Id") != "",
	}, ""
}

// xmMaybeSeedClaudeFingerprint 种子 key 的真实 CC 请求到达本账号时采集快照。
//
//   - 账号还没有快照：直接写入（首次采集是自动的）。
//   - 已有快照、请求版本更高：不自动升级，只把候选记到 XMClaudeFingerprintPendingExtraKey，
//     等管理员在面板里手动升级（同一个版本只写一次）。
//
// 开关关闭时也会采集（只记录、不使用），方便先采集再打开开关。
func (s *GatewayService) xmMaybeSeedClaudeFingerprint(ctx context.Context, c *gin.Context, account *Account, body []byte) {
	if account == nil || !account.IsAnthropicOAuthOrSetupToken() || c == nil || c.Request == nil {
		return
	}
	if !xmIsSeedClaudeCodeRequest(ctx, account) {
		return
	}
	snap, reason := xmBuildClaudeFingerprintFromRequest(c.Request.Header, body)
	if snap == nil {
		logger.LegacyPrintf("service.xm_fingerprint", "account %d: seed request not used for fingerprint: %s", account.ID, reason)
		return
	}
	existing, hasExisting := XMClaudeFingerprintFromAccount(account)
	extraKey := XMClaudeFingerprintExtraKey
	if hasExisting {
		if CompareVersions(snap.Version, existing.Version) <= 0 {
			return // 同版本或更旧：什么都不做
		}
		if pending, ok := XMClaudePendingFingerprintFromAccount(account); ok && CompareVersions(snap.Version, pending.Version) <= 0 {
			return // 这个版本（或更新的）已经记为待升级
		}
		extraKey = XMClaudeFingerprintPendingExtraKey
		snap.ClientID = existing.ClientID // device_id 一旦确定就不再变
	} else {
		// device_id 用账号自己的（升级、重置都不换），不用种子电脑的。
		snap.ClientID = s.xmEnsureAccountClientID(ctx, account)
	}
	id := xmGatewayRequestIdentityFromContext(ctx)
	snap.SeededAt = time.Now().Unix()
	snap.SeededAPIKeyID = id.APIKeyID
	snap.SeededIP = id.ClientIP

	value := snap.toExtraValue()
	if value == nil {
		return
	}
	if s.accountRepo != nil {
		if err := s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{extraKey: value}); err != nil {
			logger.LegacyPrintf("service.xm_fingerprint", "account %d: persist fingerprint failed: %v", account.ID, err)
			return
		}
	}
	xmSetAccountExtra(account, extraKey, value)
	if hasExisting {
		logger.LegacyPrintf("service.xm_fingerprint", "account %d: seed client is on %s, fingerprint stays at %s until upgraded in the admin panel", account.ID, snap.Version, existing.Version)
		return
	}
	// 官方的 Redis 指纹也同步成快照，开关关闭时的旧路径读到的是同一份身份。
	if s.identityService != nil && s.identityService.cache != nil {
		if err := s.identityService.cache.SetFingerprint(ctx, account.ID, snap.toFingerprint()); err != nil {
			logger.LegacyPrintf("service.xm_fingerprint", "account %d: sync redis fingerprint failed: %v", account.ID, err)
		}
	}
	logger.LegacyPrintf("service.xm_fingerprint", "account %d: fingerprint seeded %s (%s) from api key %d", account.ID, snap.Version, snap.UserAgent, snap.SeededAPIKeyID)
}

// xmPromotePendingClaudeFingerprint 计算"把待升级的候选快照升为当前快照"要写入 extra 的内容。
// 没有候选、或候选不比当前快照新时返回错误。
func xmPromotePendingClaudeFingerprint(account *Account) (map[string]any, *XMClaudeFingerprint, error) {
	pending, ok := XMClaudePendingFingerprintFromAccount(account)
	if !ok {
		return nil, nil, infraerrors.BadRequest("CLAUDE_FINGERPRINT_NO_PENDING", "no newer Claude Code version has been seen from this account's seed API key")
	}
	if current, has := XMClaudeFingerprintFromAccount(account); has {
		if CompareVersions(pending.Version, current.Version) <= 0 {
			return nil, nil, infraerrors.BadRequest("CLAUDE_FINGERPRINT_NO_PENDING", "the pending fingerprint is not newer than the current one")
		}
		pending.ClientID = current.ClientID
	} else if clientID := XMClaudeAccountClientID(account); clientID != "" {
		pending.ClientID = clientID
	}
	value := pending.toExtraValue()
	if value == nil {
		return nil, nil, infraerrors.InternalServer("CLAUDE_FINGERPRINT_ENCODE_FAILED", "failed to encode fingerprint")
	}
	return map[string]any{
		XMClaudeFingerprintExtraKey:        value,
		XMClaudeFingerprintPendingExtraKey: nil,
	}, pending, nil
}

// ===== 其他出站链路用的身份 =====

// xmClaudeFingerprintGateGlobal 给拿不到 config 的服务（用量查询）用，NewGatewayService 时登记。
var xmClaudeFingerprintGateGlobal atomic.Bool

func xmRegisterClaudeFingerprintGate(cfg *config.Config) {
	xmClaudeFingerprintGateGlobal.Store(xmClaudeFingerprintGateEnabled(cfg))
}

// xmClaudeOutboundIdentityGlobal 同 XMClaudeOutboundIdentity，开关取全局登记值。
func xmClaudeOutboundIdentityGlobal(account *Account) (*XMClaudeFingerprint, error) {
	if !xmClaudeFingerprintGateGlobal.Load() || account == nil || !account.IsAnthropicOAuthOrSetupToken() {
		return nil, nil
	}
	if snap, ok := XMClaudeFingerprintFromAccount(account); ok {
		return snap, nil
	}
	return nil, ErrXMClaudeFingerprintNotReady
}

// XMClaudeOutboundIdentity 非网关链路（用量查询、模型同步、重置额度）取账号身份。
//
//	开关关闭或非 Claude OAuth 账号：返回 (nil, nil)，调用方沿用原逻辑。
//	开关打开且快照就绪：返回快照。
//	开关打开但未就绪：ErrXMClaudeFingerprintNotReady，调用方应放弃本次上游请求。
func XMClaudeOutboundIdentity(cfg *config.Config, account *Account) (*XMClaudeFingerprint, error) {
	if !xmClaudeFingerprintGated(cfg, account) {
		return nil, nil
	}
	if snap, ok := XMClaudeFingerprintFromAccount(account); ok {
		return snap, nil
	}
	return nil, ErrXMClaudeFingerprintNotReady
}

// ===== 重置额度链路（claude_reset_*.go）=====

type xmClaudeResetAccountKey struct{}

func xmWithClaudeResetAccount(ctx context.Context, account *Account) context.Context {
	if ctx == nil || account == nil {
		return ctx
	}
	return context.WithValue(ctx, xmClaudeResetAccountKey{}, account)
}

func (s *ClaudeResetCreditService) xmGateConfig() *config.Config {
	if s == nil || s.settings == nil {
		return nil
	}
	return s.settings.cfg
}

// xmCheckResetFingerprint 指纹门控打开时，快照未就绪的账号不发重置相关请求。
func (s *ClaudeResetCreditService) xmCheckResetFingerprint(account *Account) error {
	if _, err := XMClaudeOutboundIdentity(s.xmGateConfig(), account); err != nil {
		return infraerrors.BadRequest("CLAUDE_FINGERPRINT_NOT_READY", "Claude account fingerprint not ready: use the account's seed API key from a real Claude Code client first")
	}
	return nil
}

// xmApplyResetSnapshotHeaders 重置相关请求（/api/oauth/usage、/api/oauth/profile、reset_rate_limits）
// 的 UA 与用量查询保持一致：claude-code/<快照版本>（官方用量查询的 UA 形态）。其余请求头不动。
func (s *ClaudeResetCreditService) xmApplyResetSnapshotHeaders(ctx context.Context, req *http.Request) {
	if ctx == nil || req == nil {
		return
	}
	account, _ := ctx.Value(xmClaudeResetAccountKey{}).(*Account)
	snap, err := XMClaudeOutboundIdentity(s.xmGateConfig(), account)
	if err != nil || snap == nil {
		return
	}
	req.Header.Set("User-Agent", snap.XMClaudeCodeAppUserAgent())
}

// XMApplyClaudeSnapshotRequestHeaders 给非网关链路的请求套上快照 UA 与 stainless/x-app。
func XMApplyClaudeSnapshotRequestHeaders(h http.Header, snap *XMClaudeFingerprint) {
	if h == nil || snap == nil {
		return
	}
	setHeaderRaw(h, "User-Agent", snap.UserAgent)
	for key, value := range snap.Headers {
		if value != "" {
			setHeaderRaw(h, resolveWireCasing(key), value)
		}
	}
}

// XMClaudeCodeAppUserAgent 访问 /api/oauth/* 等非 messages 接口用的 UA：claude-code/<版本>。
// 形态沿用 sub2api 官方用量查询的默认 UA（repository/claude_usage_service.go 的
// defaultUsageUserAgent = "claude-code/2.1.7"），只把版本换成快照版本。用量查询和重置额度共用。
func (fp *XMClaudeFingerprint) XMClaudeCodeAppUserAgent() string {
	if fp == nil || fp.Version == "" {
		return ""
	}
	return "claude-code/" + fp.Version
}
