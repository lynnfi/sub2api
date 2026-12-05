package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
)

func xmGuardTestService(cache *stubIdentityCache) *GatewayService {
	return &GatewayService{identityService: NewIdentityService(cache)}
}

func xmGuardOAuthAccount() *Account {
	return &Account{ID: 9, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
}

func xmGuardCLIVersion(patchDelta int) string {
	// 取运行期下限之上的版本，避免与 floor 抬升耦合。
	major, minor, patch, ok := parseUserAgentVersion("claude-cli/" + claude.EffectiveCLIVersion())
	if !ok {
		panic("bad effective cli version")
	}
	return fmt.Sprintf("%d.%d.%d", major, minor, patch+patchDelta)
}

func xmCCHeaders(version string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", "claude-cli/"+version+" (external, claude-vscode, agent-sdk/0.3.300)")
	h.Set("X-Stainless-Lang", "js")
	h.Set("X-Stainless-Package-Version", "0.128.0")
	h.Set("X-Stainless-OS", "MacOS")
	h.Set("X-Stainless-Arch", "arm64")
	h.Set("X-Stainless-Runtime", "node")
	h.Set("X-Stainless-Runtime-Version", "v26.12.1")
	return h
}

func xmPythonSDKHeaders() http.Header {
	h := http.Header{}
	h.Set("User-Agent", "python-requests/2.34.2")
	h.Set("X-Stainless-Lang", "python")
	h.Set("X-Stainless-OS", "Linux")
	h.Set("X-Stainless-Runtime", "CPython")
	h.Set("X-Stainless-Runtime-Version", "3.14.0")
	return h
}

// 空缓存时第一个请求来自脚本：不能把脚本 UA / Python SDK 的 stainless 头写成账号身份。
func TestXMFingerprintGuardScriptCannotCreateFingerprint(t *testing.T) {
	cache := &stubIdentityCache{}
	svc := xmGuardTestService(cache)

	fp, err := svc.xmResolveOAuthFingerprint(context.Background(), xmGuardOAuthAccount(), xmPythonSDKHeaders())
	require.NoError(t, err)

	df := defaultFingerprint()
	require.Equal(t, df.UserAgent, fp.UserAgent)
	require.Equal(t, df.StainlessLang, fp.StainlessLang)
	require.Equal(t, df.StainlessRuntime, fp.StainlessRuntime)
	require.Equal(t, df.StainlessRuntimeVersion, fp.StainlessRuntimeVersion)
	require.NotEmpty(t, fp.ClientID)
	require.Equal(t, df.UserAgent, cache.lastSet.UserAgent)
	require.Equal(t, "js", cache.lastSet.StainlessLang)
}

// 存量被污染的指纹 + 真实 CC 请求：用 CC 的头整份重建，device_id 不变。
func TestXMFingerprintGuardHealsPoisonedCacheFromClaudeCode(t *testing.T) {
	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		ClientID:                "ae5155779ecf241b",
		UserAgent:               "python-requests/2.34.2",
		StainlessLang:           "python",
		StainlessPackageVersion: "0.94.0",
		StainlessOS:             "Linux",
		StainlessArch:           "arm64",
		StainlessRuntime:        "CPython",
		StainlessRuntimeVersion: "3.14.0",
		UpdatedAt:               time.Now().Unix(),
	}}
	svc := xmGuardTestService(cache)
	version := xmGuardCLIVersion(1)

	fp, err := svc.xmResolveOAuthFingerprint(context.Background(), xmGuardOAuthAccount(), xmCCHeaders(version))
	require.NoError(t, err)

	require.Equal(t, "ae5155779ecf241b", fp.ClientID)
	require.Equal(t, "claude-cli/"+version+" (external, claude-vscode, agent-sdk/0.3.300)", fp.UserAgent)
	require.Equal(t, "js", fp.StainlessLang)
	require.Equal(t, "MacOS", fp.StainlessOS)
	require.Equal(t, "node", fp.StainlessRuntime)
	require.Equal(t, "v26.12.1", fp.StainlessRuntimeVersion)
	require.Equal(t, fp.UserAgent, cache.fingerprint.UserAgent, "修复结果必须回写缓存")
	require.Equal(t, "ae5155779ecf241b", cache.fingerprint.ClientID)
}

// 存量被污染的指纹 + 又一个脚本请求：修复成默认 claude-cli 指纹，不能留下任何 python 字段。
func TestXMFingerprintGuardHealsPoisonedCacheFromScript(t *testing.T) {
	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		ClientID:         "ae5155779ecf241b",
		UserAgent:        "python-requests/2.34.2",
		StainlessLang:    "python",
		StainlessRuntime: "CPython",
		UpdatedAt:        time.Now().Unix(),
	}}
	svc := xmGuardTestService(cache)

	fp, err := svc.xmResolveOAuthFingerprint(context.Background(), xmGuardOAuthAccount(), xmPythonSDKHeaders())
	require.NoError(t, err)

	df := defaultFingerprint()
	require.Equal(t, "ae5155779ecf241b", fp.ClientID)
	require.Equal(t, df.UserAgent, fp.UserAgent)
	require.Equal(t, df.StainlessLang, fp.StainlessLang)
	require.Equal(t, df.StainlessRuntime, fp.StainlessRuntime)
	require.Equal(t, df.UserAgent, cache.fingerprint.UserAgent)
}

// 正常的 claude-cli 指纹 + 脚本请求：原样返回，不写缓存。
func TestXMFingerprintGuardScriptDoesNotTouchHealthyFingerprint(t *testing.T) {
	cached := &Fingerprint{
		ClientID:                "77e8cde04b54f314",
		UserAgent:               "claude-cli/" + xmGuardCLIVersion(0) + " (external, claude-vscode, agent-sdk/0.3.300)",
		StainlessLang:           "js",
		StainlessPackageVersion: "0.128.0",
		StainlessOS:             "MacOS",
		StainlessArch:           "arm64",
		StainlessRuntime:        "node",
		StainlessRuntimeVersion: "v26.12.1",
		UpdatedAt:               time.Now().Unix(),
	}
	cache := &stubIdentityCache{fingerprint: cached}
	svc := xmGuardTestService(cache)

	h := xmPythonSDKHeaders()
	h.Set("User-Agent", "python-requests/99.0.0") // 版本再高也不能触发升级
	fp, err := svc.xmResolveOAuthFingerprint(context.Background(), xmGuardOAuthAccount(), h)
	require.NoError(t, err)

	require.Equal(t, *cached, *fp)
	require.Equal(t, 0, cache.setCalls)
}

// 真实 CC 的常规升级不受影响。
func TestXMFingerprintGuardClaudeCodeUpgradeStillWorks(t *testing.T) {
	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		ClientID:                "77e8cde04b54f314",
		UserAgent:               "claude-cli/" + xmGuardCLIVersion(0) + " (external, cli)",
		StainlessLang:           "js",
		StainlessPackageVersion: "0.128.0",
		StainlessOS:             "MacOS",
		StainlessArch:           "arm64",
		StainlessRuntime:        "node",
		StainlessRuntimeVersion: "v26.12.1",
		UpdatedAt:               time.Now().Unix(),
	}}
	svc := xmGuardTestService(cache)
	version := xmGuardCLIVersion(2)

	fp, err := svc.xmResolveOAuthFingerprint(context.Background(), xmGuardOAuthAccount(), xmCCHeaders(version))
	require.NoError(t, err)
	require.Contains(t, fp.UserAgent, "claude-cli/"+version)
	require.Equal(t, "77e8cde04b54f314", fp.ClientID)
}

func TestXMIsClaudeCLIUserAgent(t *testing.T) {
	require.True(t, xmIsClaudeCLIUserAgent("claude-cli/2.1.333 (external, claude-vscode, agent-sdk/0.3.314)"))
	require.False(t, xmIsClaudeCLIUserAgent("python-requests/2.34.2"))
	require.False(t, xmIsClaudeCLIUserAgent("Python-urllib/3.14"))
	require.False(t, xmIsClaudeCLIUserAgent("Go-http-client/1.1"))
	require.False(t, xmIsClaudeCLIUserAgent("claude-cli/999.0.0-local (undefined, cli)"))
	require.False(t, xmIsClaudeCLIUserAgent(""))
}
