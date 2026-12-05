package service

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// xm 分支：strict 粘性会话的回复记录（规则见 gateway_xm_strict_sticky.go）。
//
// 截取上游实际生成的回复（文本块解码后的内容、tool_use id，不含 thinking），在 message_stop
// 转发给客户端之前同步写进 Redis：带工具调用的 agent 客户端拿到回复后几毫秒就会发下一轮。
// 客户端按 Esc 断开后网关仍会把上游读完，所以记录的总是完整回复，客户端手里的半截是它的开头。
//
// 记录范围：对话谱系（fork / 无 session_id 用），以及带 session_id 的会话自己的 "sid:<id>"。
//
// Esc 后用户马上发下一条时，上游可能还在生成、message_stop 还没到：截取钩子一发现客户端已断开
// （请求 context 已取消），就先用已截到的内容写一条临时前缀（先截取后转发，所以已截到的一定覆盖
// 客户端手里的半截），message_stop 时再用完整回复覆盖它。
//
// 钩子：handleStreamingResponse / handleStreamingResponseAnthropicAPIKeyPassthrough 每个 SSE data
// 调一次 xmStrictObserveSSE；两个非流式处理在写回响应体前调 xmStrictObserveResponseBody。

const xmStrictReplyCaptureMaxBytes = 1 << 20

// XMStrictReplyRecord 一条本网关生成的回复。
type XMStrictReplyRecord struct {
	// Lineage 对话谱系（首轮问答哈希），用于登记 / 续期 "fx:<lineage>"，可以为空。
	Lineage string
	// Scopes 记录范围；ReplaceHead 为 true 时覆盖该范围最新一条前缀（之前写过临时前缀）。
	Scopes []XMStrictRecordScope
	// Fingerprint 为空表示临时前缀：只写前缀，不进回复记录。
	Fingerprint string
	Prefix      XMStrictReplyPrefix
	AccountID   int64
	// RegisterLineage 这是对话的第一条回复：把谱系登记到服务它的账号（fork / 无 session_id 的路由凭据）。
	RegisterLineage bool
	At              time.Time
}

// XMStrictRecordScope 一个记录范围。
type XMStrictRecordScope struct {
	Scope       string
	ReplaceHead bool
}

type xmStrictReplyBlock struct {
	isTool bool
	id     string
	text   strings.Builder
}

type xmStrictReplyCapture struct {
	blocks   map[int64]*xmStrictReplyBlock
	order    []int64
	size     int
	broken   bool
	recorded bool
	// disconnectChecked 已处理过客户端断开；provisionalScopes 写过临时前缀的范围。
	disconnectChecked bool
	provisionalScopes []string
}

func (r *xmStrictReplyCapture) reset() {
	r.blocks, r.order, r.size, r.broken = nil, nil, 0, false
}

func (r *xmStrictReplyCapture) start(index int64, isTool bool, value string) {
	if r.broken {
		return
	}
	if r.blocks == nil {
		r.blocks = make(map[int64]*xmStrictReplyBlock)
	}
	if _, exists := r.blocks[index]; !exists {
		r.order = append(r.order, index)
	}
	b := &xmStrictReplyBlock{isTool: isTool}
	if isTool {
		b.id = value
	} else {
		r.appendText(b, value)
	}
	r.blocks[index] = b
}

func (r *xmStrictReplyCapture) appendText(b *xmStrictReplyBlock, text string) {
	if r.broken || b == nil || b.isTool {
		return
	}
	r.size += len(text)
	if r.size > xmStrictReplyCaptureMaxBytes {
		r.broken = true
		return
	}
	b.text.WriteString(text)
}

func (r *xmStrictReplyCapture) info() xmStrictAssistantInfo {
	var b xmStrictAssistantBuilder
	for _, idx := range r.order {
		blk := r.blocks[idx]
		if blk.isTool {
			b.addTool(blk.id)
		} else {
			b.addText(blk.text.String())
		}
	}
	return b.info()
}

func xmStrictCaptureFromGin(c *gin.Context) (*xmStrictSession, *xmStrictReplyCapture) {
	if c == nil || c.Request == nil {
		return nil, nil
	}
	sess := xmStrictSessionFromContext(c.Request.Context())
	if sess == nil || sess.capture == nil || sess.capture.recorded {
		return nil, nil
	}
	return sess, sess.capture
}

// xmStrictObserveSSE 观察一条上游 SSE data（JSON 文本）。
func (s *GatewayService) xmStrictObserveSSE(c *gin.Context, account *Account, data string) {
	sess, capture := xmStrictCaptureFromGin(c)
	if capture == nil || account == nil {
		return
	}
	ev := gjson.Parse(data)
	switch ev.Get("type").Str {
	case "message_start":
		capture.reset()
	case "content_block_start":
		cb := ev.Get("content_block")
		switch cb.Get("type").Str {
		case "text":
			capture.start(ev.Get("index").Int(), false, cb.Get("text").String())
		case "tool_use", "server_tool_use":
			capture.start(ev.Get("index").Int(), true, cb.Get("id").String())
		}
	case "content_block_delta":
		delta := ev.Get("delta")
		if delta.Get("type").Str == "text_delta" {
			capture.appendText(capture.blocks[ev.Get("index").Int()], delta.Get("text").String())
		}
	case "message_stop":
		s.xmStrictRecordReply(c.Request.Context(), sess, capture, account.ID)
		return
	}
	if !capture.disconnectChecked && c.Request.Context().Err() != nil {
		capture.disconnectChecked = true
		s.xmStrictRecordProvisional(c.Request.Context(), sess, capture, account.ID)
	}
}

// xmStrictRecordProvisional 客户端已断开、上游还没结束：先写临时前缀（只写已知的范围；对话第一条
// 回复的谱系要等完整回复才算得出，只能靠会话自己的范围）。
func (s *GatewayService) xmStrictRecordProvisional(ctx context.Context, sess *xmStrictSession, capture *xmStrictReplyCapture, accountID int64) {
	if capture.broken {
		return
	}
	reply := capture.info()
	if !reply.hasText && !reply.hasTool {
		// 客户端手里也没有任何文本 / 工具调用（思考阶段就断开），按倒数第二条校验，不需要前缀。
		return
	}
	var scopes []XMStrictRecordScope
	for _, sc := range []string{sess.SessionScope, sess.Lineage} {
		if sc != "" {
			scopes = append(scopes, XMStrictRecordScope{Scope: sc})
			capture.provisionalScopes = append(capture.provisionalScopes, sc)
		}
	}
	store := s.xmStrictStore()
	if len(scopes) == 0 || store == nil {
		return
	}
	rec := XMStrictReplyRecord{Lineage: sess.Lineage, Scopes: scopes, Prefix: xmStrictPrefixOf(reply), AccountID: accountID, At: time.Now()}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := store.XMStrictRecordReply(ctx, sess.GroupID, rec, xmStrictTTL(s.cfg), xmStrictReplyKeep); err != nil {
		slog.Warn("xm.strict_sticky.record_provisional_failed", "group_id", sess.GroupID, "key", sess.Key, "account_id", accountID, "error", err)
		capture.provisionalScopes = nil
		return
	}
	slog.Debug("xm.strict_sticky.record_provisional", "group_id", sess.GroupID, "key", sess.Key, "account_id", accountID)
}

// xmStrictObserveResponseBody 观察非流式响应体。
func (s *GatewayService) xmStrictObserveResponseBody(c *gin.Context, account *Account, body []byte) {
	sess, capture := xmStrictCaptureFromGin(c)
	if capture == nil || account == nil {
		return
	}
	capture.reset()
	var i int64
	gjson.GetBytes(body, "content").ForEach(func(_, block gjson.Result) bool {
		switch block.Get("type").Str {
		case "text":
			capture.start(i, false, block.Get("text").String())
		case "tool_use", "server_tool_use":
			capture.start(i, true, block.Get("id").String())
		}
		i++
		return true
	})
	s.xmStrictRecordReply(c.Request.Context(), sess, capture, account.ID)
}

func (s *GatewayService) xmStrictRecordReply(ctx context.Context, sess *xmStrictSession, capture *xmStrictReplyCapture, accountID int64) {
	capture.recorded = true
	if capture.broken {
		slog.Info("xm.strict_sticky.reply_too_large", "group_id", sess.GroupID, "key", sess.Key)
		return
	}
	reply := capture.info()
	if reply.fingerprint == "" {
		return
	}
	rec := XMStrictReplyRecord{
		Lineage:     sess.Lineage,
		Fingerprint: reply.fingerprint,
		Prefix:      xmStrictPrefixOf(reply),
		AccountID:   accountID,
		At:          time.Now(),
	}
	if rec.Lineage == "" {
		// 请求里没有 assistant：这就是对话的第一条回复，谱系由它确定。
		rec.Lineage = xmStrictExchange(sess.openingState, reply.parts)
		rec.RegisterLineage = rec.Lineage != ""
	}
	for _, sc := range []string{sess.SessionScope, rec.Lineage} {
		if sc == "" {
			continue
		}
		replace := false
		for _, p := range capture.provisionalScopes {
			replace = replace || p == sc
		}
		rec.Scopes = append(rec.Scopes, XMStrictRecordScope{Scope: sc, ReplaceHead: replace})
	}
	store := s.xmStrictStore()
	if len(rec.Scopes) == 0 || store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := store.XMStrictRecordReply(ctx, sess.GroupID, rec, xmStrictTTL(s.cfg), xmStrictReplyKeep); err != nil {
		slog.Warn("xm.strict_sticky.record_reply_failed", "group_id", sess.GroupID, "key", sess.Key, "lineage", rec.Lineage, "account_id", accountID, "error", err)
		return
	}
	slog.Debug("xm.strict_sticky.record_reply", "group_id", sess.GroupID, "key", sess.Key, "lineage", rec.Lineage,
		"account_id", accountID, "first_reply", rec.RegisterLineage)
}

// xmDetachBedrockUpstream Bedrock 流式请求的上游 context 与客户端断开解耦（与 Anthropic 主路径的
// detachStreamUpstreamContext 一致）：客户端按 Esc 后继续读完上游，回复记录与 usage 都完整。
func xmDetachBedrockUpstream(ctx context.Context, stream bool) context.Context {
	detached, _ := detachStreamUpstreamContext(ctx, stream)
	return detached
}
