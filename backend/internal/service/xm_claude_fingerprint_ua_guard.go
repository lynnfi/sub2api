package service

// 门控关闭时官方账号指纹的保护（xm 补丁，配合 xm_claude_fingerprint.go）。
//
// 官方 IdentityService 的指纹对"非 claude-cli 产品只校验形态"（fe2c265c9），所以第一个打到
// 账号上的 python-requests / Python-urllib / Go-http-client 等脚本请求会把自己的 UA（以及
// Anthropic Python SDK 带的 X-Stainless-Lang: python 之类）写成账号的持久身份；之后
// isNewerVersion 要求产品名一致，真实 Claude Code 永远升级不回来，自愈逻辑也只处理畸形 UA，
// 不处理"形态合法的非 claude-cli"。结果是该账号所有真实 CC 请求出站都带着脚本 UA。
//
// 这里在唯一调用点（xmResolveOAuthFingerprint 的门控关闭分支）外面包一层：
//   - 入站 UA 不是合法 claude-cli 时，交给官方函数的请求头清空，只读缓存 / 用默认指纹新建，
//     任何字段（UA、X-Stainless-*）都不会来自这个客户端；
//   - 读到的缓存指纹 UA 不是 claude-cli 时（本补丁之前被污染的存量），就地修复并回写：
//     保留 ClientID（device_id 不变），其余字段用本次真实 CC 请求的头，没有就用默认指纹。

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

// xmIsClaudeCLIUserAgent UA 是否是可以作为 Claude OAuth 账号身份的 claude-cli UA。
func xmIsClaudeCLIUserAgent(ua string) bool {
	ua = strings.TrimSpace(ua)
	return extractProduct(ua) == claudeCLIUserAgentProduct && isAcceptableFingerprintUserAgent(ua)
}

// xmGetOrCreateClaudeCLIFingerprint 同 IdentityService.GetOrCreateFingerprint，但账号指纹只会
// 由 claude-cli 客户端写入，已被非 claude-cli UA 污染的缓存会被修复。
func (s *GatewayService) xmGetOrCreateClaudeCLIFingerprint(ctx context.Context, accountID int64, headers http.Header) (*Fingerprint, error) {
	in := headers
	if !xmIsClaudeCLIUserAgent(headers.Get("User-Agent")) {
		in = http.Header{}
	}
	fp, err := s.identityService.GetOrCreateFingerprint(ctx, accountID, in)
	if err != nil || fp == nil || xmIsClaudeCLIUserAgent(fp.UserAgent) {
		return fp, err
	}

	poisoned := fp.UserAgent
	healed := xmHealNonCLIFingerprint(fp, in)
	if cache := s.identityService.cache; cache != nil {
		if err := cache.SetFingerprint(ctx, accountID, healed); err != nil {
			logger.LegacyPrintf("service.identity", "Warning: failed to heal non-claude-cli fingerprint for account %d: %v", accountID, err)
		}
	}
	logger.LegacyPrintf("service.identity",
		"Healed non-claude-cli fingerprint for account %d: %q -> %q (client_id kept)",
		accountID, poisoned, healed.UserAgent)
	return healed, nil
}

// xmHealNonCLIFingerprint 用 claude-cli 请求头（headers 可以为空）重建指纹，保留原 ClientID。
// 被污染的指纹里 X-Stainless-* 也不可信（可能来自 Python SDK），所以从默认指纹起步整份重建，
// 而不是在旧值上 merge。
func xmHealNonCLIFingerprint(cached *Fingerprint, headers http.Header) *Fingerprint {
	healed := defaultFingerprint()
	healed.ClientID = cached.ClientID
	if healed.ClientID == "" {
		healed.ClientID = generateClientID()
	}
	if xmIsClaudeCLIUserAgent(headers.Get("User-Agent")) {
		mergeHeadersIntoFingerprint(&healed, headers)
	}
	healed.UserAgent, _ = floorClaudeCLIUserAgentVersion(healed.UserAgent)
	healed.UpdatedAt = time.Now().Unix()
	return &healed
}
