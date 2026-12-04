package handler

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// setXMGatewayRequestIdentity 把 API key ID 与客户端 IP 写进请求 context，
// 供 Claude OAuth 指纹门控判断"是不是本账号的种子 key"（见 service/xm_claude_fingerprint.go）。
func setXMGatewayRequestIdentity(c *gin.Context, apiKey *service.APIKey) {
	if c == nil || c.Request == nil || apiKey == nil {
		return
	}
	ctx := service.WithXMGatewayRequestIdentity(c.Request.Context(), apiKey.ID, ip.GetClientIP(c))
	c.Request = c.Request.WithContext(ctx)
}

// xmApplyClaudeGateVersionRejection 选号失败是因为 Claude Code 版本低于账号指纹时，
// 改成 400（客户端会直接提示升级，而不是按 503 反复重试）。
func xmApplyClaudeGateVersionRejection(c *gin.Context, classification noAccountErrorClassification) noAccountErrorClassification {
	if c == nil || c.Request == nil || classification.ModelNotFound {
		return classification
	}
	if _, _, rejected := service.XMClaudeGateVersionRejection(c.Request.Context()); rejected {
		classification.Status = http.StatusBadRequest
		classification.ErrType = "invalid_request_error"
	}
	return classification
}
