package service

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
)

// 账号"测试"按钮在指纹门控打开时的 Claude OAuth 链路（xm 补丁）。
//
// 官方测试链路自己拼请求：写死的 Linux/0.94.0 请求头、每次随机 device_id、空 account_uuid、
// 没有 billing header，在上游看来每点一次测试就多一台新设备。这里改为复用网关伪装链路：
// 请求体走 applyClaudeCodeOAuthMimicryToBody（系统提示词注入、metadata、billing header），
// 请求头走 buildUpstreamRequest（快照指纹），与线上伪装流量完全一致。快照未就绪的账号拒绝测试。

// SetGatewayService 注入网关服务，供 Claude OAuth 账号测试复用伪装链路。
func (s *AccountTestService) SetGatewayService(gateway *GatewayService) {
	if s != nil {
		s.xmGatewayService = gateway
	}
}

// XMBuildClaudeOAuthTestRequest 用网关伪装链路构造一个 "hi" 测试请求。
func (s *GatewayService) XMBuildClaudeOAuthTestRequest(ctx context.Context, account *Account, modelID, token string) (*http.Request, error) {
	if _, ok := XMClaudeFingerprintFromAccount(account); !ok {
		return nil, ErrXMClaudeFingerprintNotReady
	}
	body := []byte(`{"model":"","max_tokens":1024,"stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	body, err := sjson.SetBytes(body, "model", modelID)
	if err != nil {
		return nil, err
	}
	body = s.applyClaudeCodeOAuthMimicryToBody(ctx, nil, account, body, nil, modelID)
	req, _, err := s.buildUpstreamRequest(ctx, nil, account, body, token, "oauth", modelID, true, true)
	return req, err
}

func (s *AccountTestService) xmTestClaudeOAuthAccountConnection(c *gin.Context, account *Account, testModelID string) error {
	ctx := c.Request.Context()
	if s.xmGatewayService == nil {
		return s.sendErrorAndEnd(c, "Gateway service unavailable for fingerprinted account test")
	}
	if _, ok := XMClaudeFingerprintFromAccount(account); !ok {
		return s.sendErrorAndEnd(c, "账号指纹未就绪：先用该账号的种子 API key 从真实 Claude Code 客户端发起一次对话，再测试")
	}
	authToken := account.GetCredential("access_token")
	if authToken == "" {
		return s.sendErrorAndEnd(c, "No access token available")
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})

	req, err := s.xmGatewayService.XMBuildClaudeOAuthTestRequest(ctx, account, testModelID, authToken)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to create request: %s", err.Error()))
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		errMsg := fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body))
		if resp.StatusCode == http.StatusForbidden {
			_ = s.accountRepo.SetError(ctx, account.ID, errMsg)
		}
		return s.sendErrorAndEnd(c, errMsg)
	}
	return s.processClaudeStream(c, resp.Body)
}
