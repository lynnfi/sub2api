package service

// claudeOAuthTransparentPassthroughEnabled 对应 gateway.claude_oauth_transparent_passthrough。
//
// 开启后，Claude OAuth 账号 + 非 Claude Code 客户端的请求跳过所有请求体伪装
// （系统提示词/计费块注入、metadata.user_id、temperature/max_tokens/tools/
// context_management 补齐、工具重命名、cache 断点），请求体原样转发，
// 让上游返回的 usage.input_tokens 与官方 API 一致。
//
// 只影响请求体；UA、anthropic-beta 等请求头仍按 shouldMimicClaudeCode 处理，
// 真实 Claude Code 客户端本来就不走伪装路径，不受影响。
func (s *GatewayService) claudeOAuthTransparentPassthroughEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.ClaudeOAuthTransparentPassthrough
}
