package service

import (
	"context"
	"encoding/binary"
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
	"github.com/tidwall/gjson"
)

// xm 分支：strict 粘性会话（gateway.claude_strict_sticky_groups，默认 "*" = 全部 Claude 分组，"off" 关闭）。
//
// 官方粘性会话是"尽量粘"：账号限流 / 满载 / 上游报错时会删绑定或换号。strict 模式下会话
// 只能在本网关从零开始，首轮选号后永久绑定这个账号：
//
//   - 会话 key：metadata.user_id 里的 session_id（或 X-Claude-Code-Session-Id）→ "sid:<id>"；
//     没有 session_id 的客户端用种子指纹（见 xmStrictAnchors）：首轮用开场白 "fp:<hash>"，
//     带历史后用首轮问答 "fx:<hash>"（第一次见到时从 fp: 接管）。
//   - 没有绑定 + 请求不带历史：正常调度，选中后写 pending 绑定；首次上游成功后转 confirmed。
//   - 没有绑定 + 请求带历史（assistant 轮次、tool_result 等）：400，提示新建 session，不调度。
//     两个例外，都说明这段历史本来就是在本网关产生的，接管为 confirmed 绑定：
//     ① 官方 sticky_session: 里有这个 session_id 的旧绑定（开关刚打开时正在进行的会话）；
//     ② 种子指纹登记过账号（fork / branch 出来的新 session：session_id 是新的，但历史原样
//        复制自原会话，指纹相同）。带 session_id 的会话每次确认绑定时都会把 fp: / fx: 登记到
//        同一账号；查找时 fx:（首轮问答，几乎唯一）优先，fp:（开场白）兜底。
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
	// XMStrictConfirmSession 键不存在或属于 accountID（pending / confirmed）时写成 confirmed 并刷新 TTL；
	// 成功时把 aliasKeys（会话的种子指纹）也写成 confirmed 指向同一账号。
	XMStrictConfirmSession(ctx context.Context, groupID int64, key string, aliasKeys []string, accountID int64, ttl time.Duration) (bool, error)
}

type xmStrictSession struct {
	GroupID        int64
	Key            string
	Source         string
	BoundAccountID int64
	Confirmed      bool
	HasHistory     bool
	// AliasKeys 确认绑定时一并登记到同一账号的指纹 key（带 session_id 的会话：fp: + fx:），
	// 供 fork 出来的新 session 找回。
	AliasKeys []string
	// FallbackKeys 带历史却没有绑定时依次查找的指纹 key（fx: 优先，其次 fp:），命中就接管。
	FallbackKeys []string

	// pinned：本请求走的是"只用绑定账号"路径，上游错误不 failover。
	pinned bool
	// replaceable：本请求允许覆盖的旧绑定值（失败过 / 判定不可用的 pending，或指纹 key 的坏账号）。
	replaceable []string
}

type xmStrictSessionCtxKey struct{}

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

// XMStrictRejectError 带历史却没有绑定的请求：直接 400，不调度。
type XMStrictRejectError struct {
	Source string
}

func (e *XMStrictRejectError) Error() string {
	return "strict sticky: conversation history without a session binding"
}

func (e *XMStrictRejectError) Status() int { return http.StatusBadRequest }

func (e *XMStrictRejectError) ClientMessage() string {
	return "该对话不是在本网关从头开始的，无法接续，请创建新的 session 继续。" +
		"(This conversation did not start on this gateway and cannot be continued here; please start a new session.)"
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

// xmStrictAnchors 会话的两级种子指纹。要求同一对话从第 1 轮到第 N 轮（以及 fork 出来的副本）
// 算出同一个值，同时只看请求体里很小的固定片段。
//
// opening（L1，"fp:"）——开场白，第 1 轮就能算：
//   - API Key ID：隔离不同用户。
//   - UA 产品名（去掉版本号）：客户端升级不影响；区分不同客户端。
//   - system 前 1KB：日期、环境信息、git 状态这类动态内容一般在提示词末尾；块按 JSON 原始
//     字符串取，string / 数组两种写法结果一致，cache_control 不参与；跳过计费头块。
//   - 第一条 user 消息的全部文本块（每块原始 JSON 字符串前 2KB + 长度，最多 16 块）。不能只取
//     第一块：Claude Code 的第一块是 CLAUDE.md / 日期之类的 system-reminder，同一项目当天的
//     所有会话都一样，用户真正的问题在后面的块里。图片等非文本块不参与。
//
// exchange（L2，"fx:"）——首轮问答 = opening + 第一条 assistant 回复的文本块与 tool_use id
// （不含 thinking：不少客户端回放历史时会丢掉旧轮次的 thinking）。模型输出几乎不会重复，
// 所以"hello"这类相同开场白的对话从第 2 轮起就各自分开。只有这条 assistant 后面还有消息
// （真实的历史轮次，不是末尾预填）时才返回，否则为 ""。
//
// 不含 model（对话中途切模型很常见）和 tools（MCP 重连、延迟加载工具都会让工具列表中途变化）。
func xmStrictAnchors(apiKeyID int64, userAgent string, systemRaw, messagesRaw []byte) (opening, exchange string) {
	d := xxhash.New()
	var idBuf [8]byte
	binary.LittleEndian.PutUint64(idBuf[:], uint64(apiKeyID))
	_, _ = d.WriteString("xm-strict-fp-v2\x00")
	_, _ = d.Write(idBuf[:])
	_, _ = d.WriteString(xmUserAgentProduct(userAgent))
	_, _ = d.WriteString("\x00")

	budget := xmStrictSystemPrefixBytes
	writeSys := func(raw string) {
		if budget <= 0 {
			return
		}
		if len(raw) > budget {
			raw = raw[:budget]
		}
		_, _ = d.WriteString(raw)
		budget -= len(raw)
	}
	sys := gjson.Parse(xmBytesView(systemRaw))
	switch {
	case sys.Type == gjson.String:
		writeSys(sys.Raw)
	case sys.IsArray():
		sys.ForEach(func(_, block gjson.Result) bool {
			text := block.Get("text")
			if text.Type != gjson.String {
				return true
			}
			if strings.HasPrefix(strings.TrimSpace(text.Str), "x-anthropic-billing-header") {
				return true
			}
			writeSys(text.Raw)
			return budget > 0
		})
	}
	_, _ = d.WriteString("\x00")

	var lenBuf [8]byte
	writePart := func(raw string) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(raw)))
		_, _ = d.Write(lenBuf[:])
		if len(raw) > xmStrictFirstBlockBytes {
			raw = raw[:xmStrictFirstBlockBytes]
		}
		_, _ = d.WriteString(raw)
	}
	wroteAssistant := false
	followed := xmStrictWalkOpening(messagesRaw,
		writePart,
		func() { opening = strconv.FormatUint(d.Sum64(), 16); _, _ = d.WriteString("\x00assistant\x00") },
		func(raw string) { writePart(raw); wroteAssistant = true },
	)
	if opening == "" {
		opening = strconv.FormatUint(d.Sum64(), 16)
	}
	if followed && wroteAssistant {
		exchange = strconv.FormatUint(d.Sum64(), 16)
	}
	return opening, exchange
}

// xmStrictWalkOpening 一次遍历：第一条 user 消息的文本块逐个交给 onUser（最多 16 块，字符串
// content 算一块），结束后调 onUserDone；之后第一条 assistant 消息的文本块 / tool_use id 交给
// onAssistant。返回这条 assistant 后面是否还有消息。
func xmStrictWalkOpening(messagesRaw []byte, onUser func(raw string), onUserDone func(), onAssistant func(raw string)) (followed bool) {
	const (
		wantUser = iota
		wantAssistant
		wantNext
	)
	state := wantUser
	gjson.Parse(xmBytesView(messagesRaw)).ForEach(func(_, msg gjson.Result) bool {
		switch state {
		case wantNext:
			followed = true
			return false
		case wantUser:
			if msg.Get("role").Str != "user" {
				return true
			}
			content := msg.Get("content")
			if content.Type == gjson.String {
				onUser(content.Raw)
			} else {
				n := 0
				content.ForEach(func(_, block gjson.Result) bool {
					if block.Get("type").Str == "text" {
						onUser(block.Get("text").Raw)
						n++
					}
					return n < xmStrictFirstMaxBlocks
				})
			}
			onUserDone()
			state = wantAssistant
		case wantAssistant:
			if msg.Get("role").Str != "assistant" {
				return true
			}
			content := msg.Get("content")
			if content.Type == gjson.String {
				onAssistant(content.Raw)
			} else {
				n := 0
				content.ForEach(func(_, block gjson.Result) bool {
					switch block.Get("type").Str {
					case "text":
						onAssistant(block.Get("text").Raw)
						n++
					case "tool_use", "server_tool_use":
						onAssistant(block.Get("id").Raw)
						n++
					}
					return n < xmStrictFirstMaxBlocks
				})
			}
			state = wantNext
		}
		return true
	})
	return followed
}

// xmStrictFingerprint 开场白指纹（L1）。
func xmStrictFingerprint(apiKeyID int64, userAgent string, systemRaw, messagesRaw []byte) string {
	opening, _ := xmStrictAnchors(apiKeyID, userAgent, systemRaw, messagesRaw)
	return opening
}

func xmUserAgentProduct(ua string) string {
	ua = strings.TrimSpace(ua)
	if i := strings.IndexAny(ua, "/ ("); i >= 0 {
		ua = ua[:i]
	}
	return strings.ToLower(ua)
}

// XMRequestHasHistory 请求是否携带了历史交互：非末尾的 assistant 消息、带 tool_use / thinking 的
// assistant 消息、或 user 消息里的 tool_result。只有末尾一条纯文本 assistant（预填）不算历史。
// 只看结构，不看长度：Claude Code 新会话首个请求本身就很大。
func XMRequestHasHistory(messagesRaw []byte) bool {
	history := false
	trailingAssistant := false
	gjson.Parse(xmBytesView(messagesRaw)).ForEach(func(_, msg gjson.Result) bool {
		if trailingAssistant {
			// assistant 后面还有消息：这条 assistant 是真实轮次。
			history = true
			return false
		}
		content := msg.Get("content")
		switch msg.Get("role").Str {
		case "assistant":
			trailingAssistant = true
			content.ForEach(func(_, block gjson.Result) bool {
				switch block.Get("type").Str {
				case "tool_use", "server_tool_use", "thinking", "redacted_thinking":
					history = true
					return false
				}
				return true
			})
		case "user":
			content.ForEach(func(_, block gjson.Result) bool {
				if block.Get("type").Str == "tool_result" {
					history = true
					return false
				}
				return true
			})
		}
		return !history
	})
	return history
}

// ===== 请求入口 =====

// XMStrictStickyBegin 在选号前调用。未启用时原样返回 ctx；带历史却没有绑定时返回 *XMStrictRejectError；
// 绑定存储读失败时返回普通 error（handler 回 503，客户端会重试）。
func (s *GatewayService) XMStrictStickyBegin(ctx context.Context, groupID *int64, apiKeyID int64, userAgent, headerSessionID string, parsed *ParsedRequest) (context.Context, error) {
	if s == nil || parsed == nil || !xmStrictStickyEnabledForGroup(s.cfg, groupID) {
		return ctx, nil
	}
	store := s.xmStrictStore()
	if store == nil {
		return ctx, nil
	}
	sess := &xmStrictSession{GroupID: derefGroupID(groupID)}
	opening, exchange := xmStrictAnchors(apiKeyID, userAgent, parsed.SystemRaw(), parsed.MessagesRaw())
	openingKey, exchangeKey := "fp:"+opening, ""
	if exchange != "" {
		exchangeKey = "fx:" + exchange
	}
	if sid := xmStrictSessionID(parsed, headerSessionID); sid != "" {
		sess.Key, sess.Source = "sid:"+sid, XMStrictSourceSessionID
		if exchangeKey != "" {
			sess.AliasKeys = append(sess.AliasKeys, exchangeKey)
			sess.FallbackKeys = append(sess.FallbackKeys, exchangeKey)
		}
		sess.AliasKeys = append(sess.AliasKeys, openingKey)
		sess.FallbackKeys = append(sess.FallbackKeys, openingKey)
	} else {
		sess.Source = XMStrictSourceFingerprint
		if exchangeKey != "" {
			// 带历史：按首轮问答区分对话，第一次见到时从开场白绑定接管。
			sess.Key, sess.FallbackKeys = exchangeKey, []string{openingKey}
		} else {
			sess.Key = openingKey
		}
	}
	key, source := sess.Key, sess.Source
	val, err := store.XMStrictGetSession(ctx, sess.GroupID, key)
	if err != nil {
		slog.Warn("xm.strict_sticky.lookup_failed", "group_id", sess.GroupID, "key", key, "error", err)
		return ctx, fmt.Errorf("strict sticky session lookup: %w", err)
	}
	sess.BoundAccountID, sess.Confirmed = parseXMStrictValue(val)
	// sid + confirmed 永远钉住，不需要判断历史；其余情况都要用到。
	if !(sess.Confirmed && source == XMStrictSourceSessionID) {
		sess.HasHistory = XMRequestHasHistory(parsed.MessagesRaw())
	}
	if sess.BoundAccountID == 0 && sess.HasHistory {
		if s.xmStrictAdoptLegacyBinding(ctx, store, sess, xmStrictMetadataSessionID(parsed)) ||
			s.xmStrictAdoptFromFingerprint(ctx, store, sess) {
			return context.WithValue(ctx, xmStrictSessionCtxKey{}, sess), nil
		}
		slog.Info("xm.strict_sticky.reject_history",
			"group_id", sess.GroupID, "key", key, "source", source, "model", parsed.Model)
		return ctx, &XMStrictRejectError{Source: source}
	}
	slog.Debug("xm.strict_sticky.begin",
		"group_id", sess.GroupID, "key", key, "source", source,
		"bound_account_id", sess.BoundAccountID, "confirmed", sess.Confirmed, "has_history", sess.HasHistory)
	return context.WithValue(ctx, xmStrictSessionCtxKey{}, sess), nil
}

// xmStrictAdoptLegacyBinding 带历史、没有 strict 绑定，但官方粘性会话（sticky_session:，TTL 1 小时）
// 里有这个 session_id 的绑定：说明会话就是在本网关开始的（典型场景是刚升级 / 刚打开开关时正在
// 进行的 Claude Code 会话），接管成 confirmed 绑定，而不是 400。指纹 key 没有对应的旧绑定。
func (s *GatewayService) xmStrictAdoptLegacyBinding(ctx context.Context, store XMStrictSessionStore, sess *xmStrictSession, metadataSessionID string) bool {
	if metadataSessionID == "" || sess.Source != XMStrictSourceSessionID || s.cache == nil {
		return false
	}
	legacyID, err := s.cache.GetSessionAccountID(ctx, sess.GroupID, metadataSessionID)
	if err != nil || legacyID <= 0 {
		return false
	}
	return s.xmStrictAdopt(ctx, store, sess, legacyID, "legacy_sticky")
}

// xmStrictAdoptFromFingerprint 带历史、没有绑定，依次查 FallbackKeys（fx: 首轮问答优先，fp: 开场白
// 兜底），命中就接管到同一账号：
//   - 带 session_id：fork / branch 出来的新 session，历史原样复制自登记过的原会话；
//   - 没有 session_id：对话第 2 轮第一次用 fx: 当 key，从第 1 轮的 fp: 绑定接管。
func (s *GatewayService) xmStrictAdoptFromFingerprint(ctx context.Context, store XMStrictSessionStore, sess *xmStrictSession) bool {
	for _, fk := range sess.FallbackKeys {
		val, err := store.XMStrictGetSession(ctx, sess.GroupID, fk)
		if err != nil {
			slog.Warn("xm.strict_sticky.fingerprint_lookup_failed", "group_id", sess.GroupID, "fingerprint_key", fk, "error", err)
			return false
		}
		if accountID, _ := parseXMStrictValue(val); accountID > 0 {
			return s.xmStrictAdopt(ctx, store, sess, accountID, "fingerprint "+fk[:3])
		}
	}
	return false
}

// xmStrictAdopt 把会话 key 写成指向 accountID 的 confirmed 绑定（键已存在时以 Redis 里的为准）。
func (s *GatewayService) xmStrictAdopt(ctx context.Context, store XMStrictSessionStore, sess *xmStrictSession, accountID int64, via string) bool {
	value := xmStrictValue(xmStrictValueConfirmed, accountID)
	cur, err := store.XMStrictClaimSession(ctx, sess.GroupID, sess.Key, value, nil, xmStrictTTL(s.cfg))
	if err != nil {
		slog.Warn("xm.strict_sticky.adopt_failed", "via", via, "group_id", sess.GroupID, "key", sess.Key, "account_id", accountID, "error", err)
		return false
	}
	// 并发请求可能抢先写了别的值，以 Redis 里的为准。
	sess.BoundAccountID, sess.Confirmed = parseXMStrictValue(cur)
	if sess.BoundAccountID <= 0 {
		return false
	}
	slog.Info("xm.strict_sticky.adopt", "via", via, "group_id", sess.GroupID, "key", sess.Key, "account_id", sess.BoundAccountID)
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
	ok, err := store.XMStrictConfirmSession(ctx, sess.GroupID, sess.Key, sess.AliasKeys, accountID, xmStrictTTL(s.cfg))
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
