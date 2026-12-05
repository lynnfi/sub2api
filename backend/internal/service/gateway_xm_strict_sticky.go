package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/cespare/xxhash/v2"
)

// xm 分支：strict 粘性会话（gateway.claude_strict_sticky_groups，默认 "*" = 全部 Claude 分组，"off" 关闭）。
//
// 官方粘性会话是"尽量粘"：账号限流 / 满载 / 上游报错时会删绑定或换号。strict 模式下会话
// 只能在本网关从零开始，首轮选号后永久绑定这个账号：
//
//   - 会话 key：metadata.user_id 里的 session_id（或 X-Claude-Code-Session-Id）→ "sid:<id>"；
//     没有 session_id 的客户端：不带历史时用开场白 "fp:<hash>"，带历史时用对话谱系 "fx:<lineage>"。
//   - 对话谱系 lineage = 开场白 + 第一条 assistant 回复（首轮问答，见 gateway_xm_strict_anchor.go）。
//   - 回复记录（gateway_xm_strict_reply.go）：本网关每生成一条回复，就在 message_stop 转发给客户端
//     之前把它的指纹记进 "rp:<lineage>"（最近 64 条），把明文前缀记进 "rl:<lineage>"（最近 2 条）；
//     对话的第一条回复还会登记 "fx:<lineage>" → 服务它的账号。这些只来自上游实际生成的回复，
//     从不取自客户端发来的历史。
//   - 不带历史：正常调度，选中后写 pending 绑定；首次上游成功后转 confirmed。
//   - 带历史（宁可错杀）：历史末尾必须是本网关生成的（xmStrictVerifyTail：最后一条完整指纹命中 /
//     半截回复与最近回复前缀吻合 / 思考阶段中断时看倒数第二条），否则 400，不论 session_id 是否
//     已绑定——用户中途切到别的渠道再回来，别处的回复追加在末尾，第一次回来就会被拦。
//     算不出谱系（第一条 assistant 没有文本也没有工具调用）也是 400。
//     末尾校验通过、session_id 没有绑定 → fork / branch 出来的会话，接管到谱系登记的账号；
//     绑定账号与谱系账号不一致也是 400。
//   - Claude Code 的压缩请求例外：历史清洗成纯文本后放行（gateway_xm_strict_compact.go）。
//   - 已绑定：只用绑定账号，不 failover。账号短期不可用（≤5 分钟能恢复）回 429 + Retry-After，
//     长期不可用（限流久、额度用完、停用、删除、移出分组……）回 400 提示新建 session。
//
// 例外（换号不丢任何上下文的场景才允许）：
//   - pending 绑定（还没有上游成功过）+ 不带历史的请求：绑定账号失败 / 不可用时照常换号并改绑。
//   - 指纹 key + 不带历史的请求 + 绑定账号不可用：同一个指纹可能是"开场白相同的新对话"，
//     改绑到新账号，否则用户换了 session 也会因为同样的开场白一直卡在坏账号上。
//
// Redis：xm_strict_session:{groupID}:{key} → "p:<accountID>" / "c:<accountID>"，
// confirmed 绑定按 gateway.claude_strict_sticky_ttl 滑动过期（默认 30 天）。

const (
	xmStrictValuePending   = "p:"
	xmStrictValueConfirmed = "c:"

	xmStrictPendingTTL        = time.Hour
	xmStrictDefaultTTL        = 30 * 24 * time.Hour
	xmStrictShortWaitMax      = 5 * time.Minute
	xmStrictRPMRetryAfter     = 20 * time.Second
	xmStrictMaxRawSessionID   = 64
	xmStrictSystemPrefixBytes = 1024
	xmStrictFirstBlockBytes   = 2048
	xmStrictFirstMaxBlocks    = 16

	XMStrictSourceSessionID   = "session_id"
	XMStrictSourceFingerprint = "fingerprint"
)

// XMStrictSessionStore 由 repository 的 gatewayCache 实现（可选接口，类型断言获取）。
type XMStrictSessionStore interface {
	// XMStrictGetSession 返回绑定值（"p:<id>" / "c:<id>"），不存在时返回 ""。
	XMStrictGetSession(ctx context.Context, groupID int64, key string) (string, error)
	// XMStrictClaimSession 键不存在、已等于 value、或当前值在 replaceable 里时写入 value；
	// 返回操作后的当前值。
	XMStrictClaimSession(ctx context.Context, groupID int64, key, value string, replaceable []string, ttl time.Duration) (string, error)
	// XMStrictConfirmSession 键不存在或属于 accountID（pending / confirmed）时写成 confirmed 并刷新 TTL。
	XMStrictConfirmSession(ctx context.Context, groupID int64, key string, accountID int64, ttl time.Duration) (bool, error)
	// XMStrictLookup 一次往返读出：会话绑定、谱系登记，以及每个记录范围里 fingerprints 的命中与最近两条回复的前缀。
	XMStrictLookup(ctx context.Context, groupID int64, key, lineage string, scopes []string, fingerprints []string) (XMStrictLookupResult, error)
	// XMStrictRecordReply 把一条本网关生成的回复记进 rec.Scopes 的每个范围（回复记录保留最近 keep 条，
	// 前缀保留最近 2 条）。Fingerprint 为空表示临时前缀（客户端已断开、上游还没结束）。
	XMStrictRecordReply(ctx context.Context, groupID int64, rec XMStrictReplyRecord, ttl time.Duration, keep int) error
}

// XMStrictLookupResult XMStrictLookup 的结果。
type XMStrictLookupResult struct {
	// Binding 会话 key 的绑定值；Lineage 谱系登记值（"c:<accountID>"），都可能为空。
	Binding string
	Lineage string
	// Scopes 与请求的 scopes 一一对应。
	Scopes []XMStrictScopeResult
}

// XMStrictScopeResult 一个记录范围（对话谱系，或带 session_id 会话的 "sid:<id>"）的查询结果。
type XMStrictScopeResult struct {
	// Hits 与 fingerprints 一一对应。
	Hits []bool
	// Prefixes 最近两条回复的前缀，新的在前。
	Prefixes []XMStrictReplyPrefix
}

type xmStrictSession struct {
	GroupID        int64
	Key            string
	Source         string
	BoundAccountID int64
	Confirmed      bool
	HasHistory     bool
	// Lineage 请求历史的对话谱系（首轮问答哈希），请求不带真实历史时为空。
	Lineage string
	// SessionScope 带 session_id 的会话自己的回复记录范围 "sid:<id>"。会话第一条回复被 Esc 打断时
	// 客户端手里的谱系和我们记录的对不上，已绑定的会话靠它校验。
	SessionScope string
	// Compaction Claude Code 压缩请求（历史已清洗）。
	Compaction bool

	// openingState 开场白哈希的中间状态：截取到对话第一条回复时在它上面续算谱系。
	openingState xxhash.Digest
	// capture 截取本请求的上游回复并记录；压缩请求、末尾预填的请求为空。
	capture *xmStrictReplyCapture

	// pinned：本请求走的是"只用绑定账号"路径，上游错误不 failover。
	pinned bool
	// replaceable：本请求允许覆盖的旧绑定值（失败过 / 判定不可用的 pending，或指纹 key 的坏账号）。
	replaceable []string
}

type xmStrictSessionCtxKey struct{}
type xmStrictAutoCompactCtxKey struct{}

// XMStrictSetAutoCompact 标记这次请求是因为历史校验失败而自动触发的压缩重试（handler 内部使用）。
// 有了这个标记，XMStrictStickyBegin 对任意历史请求都执行压缩清洗，不再要求客户端是 Claude Code
// 或者携带特定的 /compact 指令文本。
func XMStrictSetAutoCompact(ctx context.Context) context.Context {
	return context.WithValue(ctx, xmStrictAutoCompactCtxKey{}, true)
}

func xmStrictIsAutoCompact(ctx context.Context) bool {
	v, _ := ctx.Value(xmStrictAutoCompactCtxKey{}).(bool)
	return v
}

func xmStrictSessionFromContext(ctx context.Context) *xmStrictSession {
	if ctx == nil {
		return nil
	}
	sess, _ := ctx.Value(xmStrictSessionCtxKey{}).(*xmStrictSession)
	return sess
}

// XMStrictStickyPinned 本请求是否被钉在 strict 绑定账号上（handler 据此跳过 failover）。
func XMStrictStickyPinned(ctx context.Context) bool {
	sess := xmStrictSessionFromContext(ctx)
	return sess != nil && sess.pinned
}

// ===== 错误 =====

// XMStrictRejectError 带历史、但历史不能证明是本网关产生的请求：直接 400，不调度。
type XMStrictRejectError struct {
	Source string
	Reason string
}

func (e *XMStrictRejectError) Error() string {
	return "strict sticky: conversation history not produced on this gateway (" + e.Reason + ")"
}

func (e *XMStrictRejectError) Status() int { return http.StatusBadRequest }

func (e *XMStrictRejectError) ClientMessage() string {
	return "该对话的历史不是在本网关产生的，无法接续。请 /clear 新开会话，或者 /compact 压缩当前会话后继续。" +
		"(This conversation's history was not produced on this gateway; run /clear to start a new session, or /compact to compact it and continue.)"
}

// XMStrictUnavailableError strict 会话绑定的账号不可用。RetryAfter > 0 为短期（429），否则为长期（400）。
type XMStrictUnavailableError struct {
	AccountID  int64
	Reason     string
	RetryAfter time.Duration
	ETA        time.Time
}

func (e *XMStrictUnavailableError) Error() string {
	return fmt.Sprintf("strict sticky: bound account %d unavailable: %s", e.AccountID, e.Reason)
}

func (e *XMStrictUnavailableError) ShortTerm() bool { return e.RetryAfter > 0 }

var xmStrictDisplayZone = time.FixedZone("UTC+8", 8*3600)

func (e *XMStrictUnavailableError) ClientMessage() string {
	if e.ShortTerm() {
		return fmt.Sprintf("当前 session 绑定的上游账号暂时不可用（%s），请约 %d 秒后重试。"+
			"(The upstream account bound to this session is temporarily unavailable; please retry shortly.)",
			e.Reason, int(e.RetryAfter.Round(time.Second).Seconds()))
	}
	eta := ""
	if !e.ETA.IsZero() {
		eta = "，预计 " + e.ETA.In(xmStrictDisplayZone).Format("2006-01-02 15:04") + "（UTC+8）恢复"
	}
	return fmt.Sprintf("当前 session 绑定的上游账号不可用（%s%s），请创建新的 session 继续。"+
		"(The upstream account bound to this session is unavailable; please start a new session.)",
		e.Reason, eta)
}

// ===== 开关 =====

type xmStrictGroups struct {
	raw string
	all bool
	ids map[int64]struct{}
}

var xmStrictGroupsCache atomic.Pointer[xmStrictGroups]

func parseXMStrictGroups(raw string) *xmStrictGroups {
	g := &xmStrictGroups{raw: raw, ids: map[int64]struct{}{}}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == "*" {
			g.all = true
			continue
		}
		if id, err := strconv.ParseInt(part, 10, 64); err == nil && id >= 0 {
			g.ids[id] = struct{}{}
		}
	}
	return g
}

func xmStrictStickyEnabledForGroup(cfg *config.Config, groupID *int64) bool {
	if cfg == nil {
		return false
	}
	raw := strings.TrimSpace(cfg.Gateway.ClaudeStrictStickyGroups)
	switch strings.ToLower(raw) {
	case "", "off", "none", "false", "disabled":
		// 空值也算关闭（直接构造的 config）；环境变量设空会被 viper 忽略、回落到默认 "*"，
		// 所以关闭要写 off。
		return false
	}
	g := xmStrictGroupsCache.Load()
	if g == nil || g.raw != raw {
		g = parseXMStrictGroups(raw)
		xmStrictGroupsCache.Store(g)
	}
	if g.all {
		return true
	}
	_, ok := g.ids[derefGroupID(groupID)]
	return ok
}

func xmStrictTTL(cfg *config.Config) time.Duration {
	if cfg != nil && cfg.Gateway.ClaudeStrictStickyTTL > 0 {
		return cfg.Gateway.ClaudeStrictStickyTTL
	}
	return xmStrictDefaultTTL
}

func (s *GatewayService) xmStrictStore() XMStrictSessionStore {
	if s == nil || s.cache == nil {
		return nil
	}
	store, _ := s.cache.(XMStrictSessionStore)
	return store
}

// ===== 绑定值 =====

func xmStrictValue(prefix string, accountID int64) string {
	return prefix + strconv.FormatInt(accountID, 10)
}

func parseXMStrictValue(v string) (accountID int64, confirmed bool) {
	switch {
	case strings.HasPrefix(v, xmStrictValueConfirmed):
		confirmed = true
		v = v[len(xmStrictValueConfirmed):]
	case strings.HasPrefix(v, xmStrictValuePending):
		v = v[len(xmStrictValuePending):]
	default:
		return 0, false
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, confirmed
}

// ===== 会话 key =====

func xmBytesView(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// xmStrictSessionID 请求携带的会话 ID：metadata.user_id 里的 session_id，其次 X-Claude-Code-Session-Id。
// 超长的取 hash。没有则返回 ""。
func xmStrictSessionID(parsed *ParsedRequest, headerSessionID string) string {
	sid := xmStrictMetadataSessionID(parsed)
	if sid == "" {
		sid = strings.TrimSpace(headerSessionID)
	}
	if len(sid) > xmStrictMaxRawSessionID {
		sid = "h" + strconv.FormatUint(xxhash.Sum64String(sid), 16)
	}
	return sid
}

// xmStrictMetadataSessionID metadata.user_id 里的 session_id。官方粘性会话对同一请求用的就是它
// （GenerateSessionHash 第一优先级），所以也是 sticky_session: 旧绑定的键。
func xmStrictMetadataSessionID(parsed *ParsedRequest) string {
	if parsed == nil || parsed.MetadataUserID == "" {
		return ""
	}
	if uid := ParseMetadataUserID(parsed.MetadataUserID); uid != nil {
		return strings.TrimSpace(uid.SessionID)
	}
	return ""
}

// ===== 请求入口 =====

// XMStrictStickyBegin 在选号前调用。未启用时原样返回 ctx；历史不能证明是本网关产生的返回
// *XMStrictRejectError；绑定存储读失败时返回普通 error（handler 回 503，客户端会重试）。
// 压缩请求返回清洗后的新请求体（否则为 nil）。
func (s *GatewayService) XMStrictStickyBegin(ctx context.Context, groupID *int64, apiKeyID int64, userAgent, headerSessionID string, parsed *ParsedRequest) (context.Context, []byte, error) {
	if s == nil || parsed == nil || !xmStrictStickyEnabledForGroup(s.cfg, groupID) {
		return ctx, nil, nil
	}
	store := s.xmStrictStore()
	if store == nil {
		return ctx, nil, nil
	}
	ins := xmStrictInspect(apiKeyID, userAgent, parsed.SystemRaw(), parsed.MessagesRaw())
	sess := &xmStrictSession{GroupID: derefGroupID(groupID), openingState: ins.openingState}
	sid := xmStrictSessionID(parsed, headerSessionID)
	if sid != "" {
		sess.Key, sess.Source = "sid:"+sid, XMStrictSourceSessionID
		sess.SessionScope = "sid:" + sid
	} else {
		sess.Source = XMStrictSourceFingerprint
	}
	history := XMRequestHasHistory(parsed.MessagesRaw())
	reject := func(reason string) (context.Context, []byte, error) {
		slog.Info("xm.strict_sticky.reject_history",
			"group_id", sess.GroupID, "key", sess.Key, "source", sess.Source, "reason", reason, "model", parsed.Model)
		return ctx, nil, &XMStrictRejectError{Source: sess.Source, Reason: reason}
	}

	// 压缩请求：清洗历史后按"不带历史"处理。
	var newBody []byte
	if history && (xmStrictIsAutoCompact(ctx) || xmStrictIsCompactionRequest(IsClaudeCodeClient(ctx), ins.lastUserText)) {
		cleaned, err := xmStrictSanitizeCompactionBody(parsed.Body.Bytes())
		if err != nil {
			return reject("compaction_sanitize_failed")
		}
		newBody, history, sess.Compaction = cleaned, false, true
		if sess.Key == "" {
			sess.Key = "fp:" + ins.opening
		}
		slog.Info("xm.strict_sticky.compaction", "group_id", sess.GroupID, "key", sess.Key)
	}

	if !history {
		if sess.Key == "" {
			sess.Key = "fp:" + ins.opening
		}
		val, err := store.XMStrictGetSession(ctx, sess.GroupID, sess.Key)
		if err != nil {
			slog.Warn("xm.strict_sticky.lookup_failed", "group_id", sess.GroupID, "key", sess.Key, "error", err)
			return ctx, nil, fmt.Errorf("strict sticky session lookup: %w", err)
		}
		sess.BoundAccountID, sess.Confirmed = parseXMStrictValue(val)
		if !sess.Compaction && !ins.endsWithAssistant {
			// 请求里没有 assistant：截取到的回复就是对话的第一条回复，用来登记谱系。
			sess.capture = &xmStrictReplyCapture{}
		}
		slog.Debug("xm.strict_sticky.begin", "group_id", sess.GroupID, "key", sess.Key, "source", sess.Source,
			"bound_account_id", sess.BoundAccountID, "confirmed", sess.Confirmed, "compaction", sess.Compaction)
		return context.WithValue(ctx, xmStrictSessionCtxKey{}, sess), newBody, nil
	}

	// 带历史：校验历史末尾是本网关生成的。
	sess.HasHistory = true
	sess.Lineage = ins.exchange
	if sess.Key == "" {
		if ins.exchange == "" {
			return reject("no_lineage")
		}
		sess.Key = "fx:" + ins.exchange
	}
	var scopes []string
	if sess.SessionScope != "" {
		scopes = append(scopes, sess.SessionScope)
	}
	if sess.Lineage != "" {
		scopes = append(scopes, sess.Lineage)
	}
	fps := []string{"", ""}
	if ins.tip != nil {
		fps[0] = ins.tip.fingerprint
	}
	if ins.prev != nil {
		fps[1] = ins.prev.fingerprint
	}
	res, err := store.XMStrictLookup(ctx, sess.GroupID, sess.Key, sess.Lineage, scopes, fps)
	if err != nil {
		slog.Warn("xm.strict_sticky.lookup_failed", "group_id", sess.GroupID, "key", sess.Key, "error", err)
		return ctx, nil, fmt.Errorf("strict sticky session lookup: %w", err)
	}
	verifyScope := func(scope string, allowEmptyFirst bool) (bool, string) {
		for i, sc := range scopes {
			if sc != scope || i >= len(res.Scopes) {
				continue
			}
			r := res.Scopes[i]
			hit := func(j int) bool { return j < len(r.Hits) && r.Hits[j] && fps[j] != "" }
			return xmStrictVerifyTail(ins.tip, ins.prev, hit(0), hit(1), r.Prefixes, allowEmptyFirst)
		}
		return false, "no_records"
	}
	lineageAccountID, lineageConfirmed := parseXMStrictValue(res.Lineage)
	if !lineageConfirmed {
		lineageAccountID = 0
	}
	sess.BoundAccountID, sess.Confirmed = parseXMStrictValue(res.Binding)

	var how string
	if sess.SessionScope != "" && sess.BoundAccountID > 0 {
		// 已绑定的会话：先看会话自己的记录（不依赖谱系，第一条回复被打断也能校验），
		// 再看谱系记录（fork 接管后、本会话还没有新回复时）。
		ok, why := verifyScope(sess.SessionScope, true)
		if !ok && sess.Lineage != "" {
			ok, _ = verifyScope(sess.Lineage, false)
		}
		if !ok {
			return reject(why)
		}
		how = why
	} else {
		if sess.Lineage == "" {
			return reject("no_lineage")
		}
		ok, why := verifyScope(sess.Lineage, false)
		if !ok {
			return reject(why)
		}
		how = why
	}
	switch {
	case sess.BoundAccountID > 0:
		if lineageAccountID > 0 && lineageAccountID != sess.BoundAccountID {
			return reject("lineage_account_mismatch")
		}
	case lineageAccountID > 0:
		// 没有绑定，但历史是本网关生成的：fork / branch 出来的新 session（无 session_id 时 key 就是谱系本身）。
		if !s.xmStrictAdopt(ctx, store, sess, lineageAccountID, "lineage") {
			return reject("adopt_failed")
		}
	default:
		return reject("no_lineage_binding")
	}
	if !ins.endsWithAssistant {
		sess.capture = &xmStrictReplyCapture{}
	}
	slog.Debug("xm.strict_sticky.begin", "group_id", sess.GroupID, "key", sess.Key, "source", sess.Source,
		"bound_account_id", sess.BoundAccountID, "confirmed", sess.Confirmed, "verified_by", how)
	return context.WithValue(ctx, xmStrictSessionCtxKey{}, sess), nil, nil
}

// xmStrictAdopt 把会话 key 写成指向 accountID 的 confirmed 绑定（键已存在时以 Redis 里的为准）。
func (s *GatewayService) xmStrictAdopt(ctx context.Context, store XMStrictSessionStore, sess *xmStrictSession, accountID int64, via string) bool {
	value := xmStrictValue(xmStrictValueConfirmed, accountID)
	cur, err := store.XMStrictClaimSession(ctx, sess.GroupID, sess.Key, value, nil, xmStrictTTL(s.cfg))
	if err != nil {
		slog.Warn("xm.strict_sticky.adopt_failed", "via", via, "group_id", sess.GroupID, "key", sess.Key, "account_id", accountID, "error", err)
		return false
	}
	// 并发请求可能抢先写了别的值，以 Redis 里的为准，但必须仍是同一账号。
	sess.BoundAccountID, sess.Confirmed = parseXMStrictValue(cur)
	if sess.BoundAccountID != accountID {
		return false
	}
	slog.Info("xm.strict_sticky.adopt", "via", via, "group_id", sess.GroupID, "key", sess.Key, "account_id", accountID)
	return true
}

// XMStrictStickyConfirm 上游成功服务本请求后调用：pending → confirmed，并顺延 TTL。
func (s *GatewayService) XMStrictStickyConfirm(ctx context.Context, accountID int64) {
	sess := xmStrictSessionFromContext(ctx)
	store := s.xmStrictStore()
	if sess == nil || store == nil || accountID <= 0 {
		return
	}
	// 上游已经服务完本请求：客户端断开也要把确认写完。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	ok, err := store.XMStrictConfirmSession(ctx, sess.GroupID, sess.Key, accountID, xmStrictTTL(s.cfg))
	if err != nil {
		slog.Warn("xm.strict_sticky.confirm_failed", "group_id", sess.GroupID, "key", sess.Key, "account_id", accountID, "error", err)
		return
	}
	if !ok {
		// 并发的首轮请求先确认了别的账号：本请求不带历史，换号没有副作用，保留先到者的绑定。
		slog.Info("xm.strict_sticky.confirm_skipped_bound_elsewhere", "group_id", sess.GroupID, "key", sess.Key, "account_id", accountID)
	}
}

// ===== 选号 =====

// xmStrictSelect 在 SelectAccountWithLoadAwareness 里、Claude Code 限制与渠道检查之后调用。
// handled=false 时走官方选号，选完由 xmStrictClaimAfterSelect 写 pending 绑定。
func (s *GatewayService) xmStrictSelect(ctx context.Context, groupID *int64, sessionHash, requestedModel string, excludedIDs map[int64]struct{}) (*AccountSelectionResult, error, bool) {
	sess := xmStrictSessionFromContext(ctx)
	if sess == nil || sess.BoundAccountID <= 0 {
		return nil, nil, false
	}
	boundID := sess.BoundAccountID
	mustPin := sess.Confirmed || sess.HasHistory
	allowReroute := func() {
		sess.replaceable = append(sess.replaceable, xmStrictValue(xmStrictValuePending, boundID))
		if !mustPin || (sess.Source == XMStrictSourceFingerprint && !sess.HasHistory) {
			sess.replaceable = append(sess.replaceable, xmStrictValue(xmStrictValueConfirmed, boundID))
		}
	}
	if !mustPin {
		if _, excluded := excludedIDs[boundID]; excluded {
			allowReroute()
			return nil, nil, false
		}
	}

	account, err := s.xmStrictCheckBound(ctx, groupID, boundID, requestedModel)
	if err != nil {
		var unavailable *XMStrictUnavailableError
		isUnavailable := errors.As(err, &unavailable)
		if !mustPin || (isUnavailable && sess.Source == XMStrictSourceFingerprint && !sess.HasHistory) {
			slog.Info("xm.strict_sticky.reroute",
				"group_id", sess.GroupID, "key", sess.Key, "account_id", boundID,
				"confirmed", sess.Confirmed, "error", err)
			allowReroute()
			return nil, nil, false
		}
		slog.Info("xm.strict_sticky.bound_unavailable",
			"group_id", sess.GroupID, "key", sess.Key, "account_id", boundID, "error", err)
		return nil, err, true
	}

	sess.pinned = mustPin
	// 绑定会话已经占过会话名额：max_sessions 不再拒绝它，只做登记。
	_ = s.checkAndRegisterSession(ctx, account, sessionHash)
	slot, err := s.tryAcquireAccountSlot(ctx, account.ID, account.Concurrency)
	if err == nil && slot.Acquired {
		return s.xmStrictSelectionResult(ctx, account, true, slot.ReleaseFunc, nil)
	}
	cfg := s.schedulingConfig()
	return s.xmStrictSelectionResult(ctx, account, false, nil, &AccountWaitPlan{
		AccountID:      account.ID,
		MaxConcurrency: account.Concurrency,
		Timeout:        cfg.StickySessionWaitTimeout,
		MaxWaiting:     cfg.StickySessionMaxWaiting,
	})
}

func (s *GatewayService) xmStrictSelectionResult(ctx context.Context, account *Account, acquired bool, release func(), plan *AccountWaitPlan) (*AccountSelectionResult, error, bool) {
	res, err := s.newSelectionResult(ctx, account, acquired, release, plan)
	if res != nil {
		res.stickySessionHit = true
	}
	return res, err, true
}

// xmStrictClaimAfterSelect 官方选号成功后写 pending 绑定（SelectAccountWithLoadAwareness 的 defer）。
func (s *GatewayService) xmStrictClaimAfterSelect(ctx context.Context, res *AccountSelectionResult, err error) {
	sess := xmStrictSessionFromContext(ctx)
	if sess == nil || err != nil || res == nil || res.Account == nil {
		return
	}
	store := s.xmStrictStore()
	if store == nil {
		return
	}
	value := xmStrictValue(xmStrictValuePending, res.Account.ID)
	cur, claimErr := store.XMStrictClaimSession(ctx, sess.GroupID, sess.Key, value, sess.replaceable, min(xmStrictPendingTTL, xmStrictTTL(s.cfg)))
	if claimErr != nil {
		slog.Warn("xm.strict_sticky.claim_failed", "group_id", sess.GroupID, "key", sess.Key, "account_id", res.Account.ID, "error", claimErr)
		return
	}
	if cur != value {
		slog.Info("xm.strict_sticky.claim_lost", "group_id", sess.GroupID, "key", sess.Key, "account_id", res.Account.ID, "current", cur)
		return
	}
	slog.Debug("xm.strict_sticky.claimed", "group_id", sess.GroupID, "key", sess.Key, "account_id", res.Account.ID)
}

// xmStrictCheckBound 读取绑定账号的完整信息并判断能否服务本请求。
// 不可用返回 *XMStrictUnavailableError；指纹门控拒绝 Claude Code 版本时返回普通错误，
// 由 xmWrapGateSelectionError 包成"请升级"的提示。
func (s *GatewayService) xmStrictCheckBound(ctx context.Context, groupID *int64, accountID int64, requestedModel string) (*Account, error) {
	var (
		account *Account
		err     error
	)
	switch {
	case s.schedulerSnapshot != nil:
		account, err = s.schedulerSnapshot.GetAccount(ctx, accountID)
	case s.accountRepo != nil:
		account, err = s.accountRepo.GetByID(ctx, accountID)
	}
	if err != nil && !errors.Is(err, ErrAccountNotFound) {
		return nil, err
	}
	unavailable := func(reason string) error {
		return &XMStrictUnavailableError{AccountID: accountID, Reason: reason}
	}
	if account == nil {
		return nil, unavailable("账号已删除")
	}
	if !account.IsActive() {
		if account.Status == StatusError {
			return nil, unavailable("账号状态异常")
		}
		return nil, unavailable("账号已停用")
	}
	if !account.Schedulable {
		return nil, unavailable("账号已暂停调度")
	}
	if !(s.cfg != nil && s.cfg.RunMode == config.RunModeSimple) && !xmStrictAccountInGroup(account, groupID) {
		return nil, unavailable("账号已移出分组")
	}
	now := time.Now()
	if account.AutoPauseOnExpired && account.ExpiresAt != nil && !now.Before(*account.ExpiresAt) {
		return nil, unavailable("账号已过期")
	}
	if !s.isAccountSchedulableForQuota(account) {
		return nil, unavailable("账号额度已用完")
	}
	if s.isAccountBlockedBySchedulingThreshold(ctx, account) {
		return nil, unavailable("账号达到调度阈值")
	}
	if requestedModel != "" && !s.isModelSupportedByAccountWithContext(ctx, account, requestedModel) {
		return nil, unavailable("账号不支持模型 " + requestedModel)
	}

	wait, reason := time.Duration(0), ""
	consider := func(until *time.Time, why string) {
		if until != nil {
			if d := until.Sub(now); d > wait {
				wait, reason = d, why
			}
		}
	}
	consider(account.RateLimitResetAt, "限流中")
	consider(account.OverloadUntil, "上游过载")
	consider(account.TempUnschedulableUntil, "临时不可调度")
	if d := account.GetRateLimitRemainingTimeWithContext(ctx, requestedModel); d > wait {
		wait, reason = d, "模型限流中"
	}
	if wait > 0 {
		e := &XMStrictUnavailableError{AccountID: accountID, Reason: reason}
		if wait <= xmStrictShortWaitMax {
			e.RetryAfter = wait
		} else {
			e.ETA = now.Add(wait)
		}
		return nil, e
	}
	if !s.isAccountSchedulableForWindowCost(ctx, account, true) {
		e := &XMStrictUnavailableError{AccountID: accountID, Reason: "账号窗口费用已达上限"}
		if account.SessionWindowEnd != nil && account.SessionWindowEnd.After(now) {
			e.ETA = *account.SessionWindowEnd
		}
		return nil, e
	}
	if !s.isAccountSchedulableForRPM(ctx, account, true) {
		return nil, &XMStrictUnavailableError{AccountID: accountID, Reason: "账号 RPM 已达上限", RetryAfter: xmStrictRPMRetryAfter}
	}
	if !s.xmClaudeGateAllows(ctx, account) {
		if _, _, tooOld := XMClaudeGateVersionRejection(ctx); tooOld {
			return nil, ErrNoAvailableAccounts
		}
		return nil, unavailable("账号指纹未就绪")
	}
	return account, nil
}

func xmStrictAccountInGroup(account *Account, groupID *int64) bool {
	if groupID == nil {
		return len(account.GroupIDs) == 0 && len(account.AccountGroups) == 0
	}
	for _, id := range account.GroupIDs {
		if id == *groupID {
			return true
		}
	}
	for _, ag := range account.AccountGroups {
		if ag.GroupID == *groupID {
			return true
		}
	}
	return false
}

// ===== 上游错误 =====

// XMStrictClassifyUpstreamFailover 钉住的请求遇到上游 failover 错误时调用。
// 返回 nil 表示原样透传给客户端（短期错误，客户端自己会重试）；
// 返回 *XMStrictUnavailableError（长期）表示改成 400 提示新建 session。
func XMStrictClassifyUpstreamFailover(accountID int64, fe *UpstreamFailoverError) *XMStrictUnavailableError {
	if fe == nil {
		return nil
	}
	switch fe.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &XMStrictUnavailableError{AccountID: accountID, Reason: "上游账号鉴权失败"}
	case http.StatusTooManyRequests:
		if wait := xmUpstreamRateLimitWait(fe.ResponseHeaders, time.Now()); wait > xmStrictShortWaitMax {
			return &XMStrictUnavailableError{AccountID: accountID, Reason: "限流中", ETA: time.Now().Add(wait)}
		}
	}
	return nil
}

// xmUpstreamRateLimitWait 从 429 响应头里取最长的等待时间：retry-after（秒或 HTTP 日期）和
// anthropic-ratelimit-*-reset（unix 秒或 RFC3339）。
func xmUpstreamRateLimitWait(h http.Header, now time.Time) time.Duration {
	var wait time.Duration
	bump := func(d time.Duration) {
		if d > wait {
			wait = d
		}
	}
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
			bump(time.Duration(secs) * time.Second)
		} else if t, err := http.ParseTime(v); err == nil {
			bump(t.Sub(now))
		}
	}
	for name, values := range h {
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, "anthropic-ratelimit-") || !strings.HasSuffix(lower, "-reset") || len(values) == 0 {
			continue
		}
		// unified 头只有在 status=rejected 时才代表本次被拒；其余维度的 reset 是窗口刷新时间，
		// 账号没被拒时不能拿来当等待时间。
		if strings.HasPrefix(lower, "anthropic-ratelimit-unified-") {
			status := strings.TrimSuffix(lower, "-reset") + "-status"
			if st := strings.ToLower(h.Get(status)); st != "" && st != "rejected" {
				continue
			}
		}
		v := strings.TrimSpace(values[0])
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
			bump(time.Unix(secs, 0).Sub(now))
		} else if t, err := time.Parse(time.RFC3339, v); err == nil {
			bump(t.Sub(now))
		}
	}
	return wait
}
