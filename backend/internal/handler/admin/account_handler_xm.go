package admin

import (
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// Claude OAuth 账号指纹快照与种子 key（xm 补丁，见 service/xm_claude_fingerprint.go）。

func (h *AccountHandler) xmClaudeSeedAdmin(c *gin.Context) (service.XMClaudeSeedAdmin, int64, bool) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return nil, 0, false
	}
	admin, ok := h.adminService.(service.XMClaudeSeedAdmin)
	if !ok {
		response.InternalError(c, "claude fingerprint admin is unavailable")
		return nil, 0, false
	}
	return admin, accountID, true
}

// GetClaudeFingerprint GET /admin/accounts/:id/xm-claude-fingerprint
// 返回快照状态和种子 key；种子 key 不存在时自动创建。
func (h *AccountHandler) GetClaudeFingerprint(c *gin.Context) {
	admin, accountID, ok := h.xmClaudeSeedAdmin(c)
	if !ok {
		return
	}
	status, err := admin.XMGetClaudeFingerprintStatus(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, status)
}

// UpgradeClaudeFingerprint POST /admin/accounts/:id/xm-claude-fingerprint/upgrade
// 把种子 key 客户端已经用上的新版本升为当前快照（手动升级，不会自动发生）。
func (h *AccountHandler) UpgradeClaudeFingerprint(c *gin.Context) {
	admin, accountID, ok := h.xmClaudeSeedAdmin(c)
	if !ok {
		return
	}
	status, err := admin.XMUpgradeClaudeFingerprint(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, status)
}

// ResetClaudeFingerprint POST /admin/accounts/:id/xm-claude-fingerprint/reset
// 清空快照，账号回到未就绪，等种子 key 重新采集。
func (h *AccountHandler) ResetClaudeFingerprint(c *gin.Context) {
	admin, accountID, ok := h.xmClaudeSeedAdmin(c)
	if !ok {
		return
	}
	status, err := admin.XMResetClaudeFingerprint(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, status)
}
