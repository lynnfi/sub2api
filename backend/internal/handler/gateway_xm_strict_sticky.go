package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// xm 分支：strict 粘性会话的 handler 钩子（规则见 service/gateway_xm_strict_sticky.go）。

// xmStrictStickyBegin 选号前调用：识别会话、查绑定、校验历史末尾；历史不能证明是本网关产生的直接 400。
// Claude Code 压缩请求会把清洗后的请求体写回 parsedReq / *body。返回 true 表示已写响应。
func (h *GatewayHandler) xmStrictStickyBegin(c *gin.Context, apiKey *service.APIKey, parsedReq *service.ParsedRequest, platform string, body *[]byte) bool {
	if platform != service.PlatformAnthropic || apiKey == nil {
		return false
	}
	ctx, newBody, err := h.gatewayService.XMStrictStickyBegin(c.Request.Context(), apiKey.GroupID, apiKey.ID,
		c.GetHeader("User-Agent"), service.ClaudeCodeSessionIDFromHeader(c), parsedReq)
	if err != nil {
		var reject *service.XMStrictRejectError
		if errors.As(err, &reject) {
			h.errorResponse(c, reject.Status(), "invalid_request_error", reject.ClientMessage())
			return true
		}
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Session binding store unavailable, please retry later")
		return true
	}
	if newBody != nil {
		if err := parsedReq.ReplaceBody(newBody); err != nil {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Failed to rewrite compaction request")
			return true
		}
		*body = parsedReq.Body.Bytes()
	}
	c.Request = c.Request.WithContext(ctx)
	return false
}

// xmStrictWriteSelectionError 绑定账号不可用：短期 429 + Retry-After，长期 400 提示新建 session。
func (h *GatewayHandler) xmStrictWriteSelectionError(c *gin.Context, err error, streamStarted bool) bool {
	var unavailable *service.XMStrictUnavailableError
	if !errors.As(err, &unavailable) {
		return false
	}
	h.xmStrictWriteUnavailable(c, unavailable, streamStarted)
	return true
}

func (h *GatewayHandler) xmStrictWriteUnavailable(c *gin.Context, e *service.XMStrictUnavailableError, streamStarted bool) {
	if e.ShortTerm() {
		secs := int(e.RetryAfter.Seconds() + 0.999)
		if secs < 1 {
			secs = 1
		}
		if !streamStarted {
			c.Header("Retry-After", strconv.Itoa(secs))
		}
		h.handleStreamingAwareError(c, http.StatusTooManyRequests, "rate_limit_error", e.ClientMessage(), streamStarted)
		return
	}
	h.handleStreamingAwareError(c, http.StatusBadRequest, "invalid_request_error", e.ClientMessage(), streamStarted)
}

// xmStrictHandleUpstreamFailover 钉住的请求遇到上游 failover 错误：不换号。长期错误改成 400 提示
// 新建 session，其余原样透传（状态码、body、限流相关响应头），由客户端自己重试。
func (h *GatewayHandler) xmStrictHandleUpstreamFailover(c *gin.Context, accountID int64, fe *service.UpstreamFailoverError, streamStarted bool) bool {
	if fe == nil || !service.XMStrictStickyPinned(c.Request.Context()) {
		return false
	}
	service.SetOpsUpstreamError(c, fe.StatusCode, service.ExtractUpstreamErrorMessage(fe.ResponseBody), "")
	if unavailable := service.XMStrictClassifyUpstreamFailover(accountID, fe); unavailable != nil {
		h.xmStrictWriteUnavailable(c, unavailable, streamStarted)
		return true
	}
	if streamStarted || len(fe.ResponseBody) == 0 || !json.Valid(fe.ResponseBody) {
		status, errType, msg := h.mapUpstreamError(fe.StatusCode)
		h.handleStreamingAwareError(c, status, errType, msg, streamStarted)
		return true
	}
	for name, values := range fe.ResponseHeaders {
		lower := strings.ToLower(name)
		if lower == "retry-after" || lower == "x-should-retry" || lower == "request-id" ||
			strings.HasPrefix(lower, "anthropic-ratelimit-") {
			for _, v := range values {
				c.Writer.Header().Add(name, v)
			}
		}
	}
	c.Data(fe.StatusCode, "application/json", fe.ResponseBody)
	return true
}

// xmStrictConfirm 上游成功服务后确认绑定并顺延 TTL。
func (h *GatewayHandler) xmStrictConfirm(c *gin.Context, accountID int64) {
	h.gatewayService.XMStrictStickyConfirm(c.Request.Context(), accountID)
}
