package repository

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 选号的候选列表读的是 buildSchedulerMetadataAccount 生成的精简副本。Claude 指纹门控在这一阶段
// 就要读快照和种子 key，这两个键必须留在副本里，否则开关一开所有 Claude OAuth 账号都选不上。
func TestSchedulerMetadataKeepsXMClaudeFingerprintGateInputs(t *testing.T) {
	account := service.Account{
		ID:       1,
		Platform: service.PlatformAnthropic,
		Type:     service.AccountTypeOAuth,
		Extra: map[string]any{
			service.XMClaudeSeedAPIKeyExtraKey: int64(77),
			service.XMClaudeFingerprintExtraKey: map[string]any{
				"client_id":  "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f809",
				"user_agent": "claude-cli/2.1.333 (external, claude-vscode, agent-sdk/0.3.333)",
				"version":    "2.1.333",
				"entrypoint": "claude-vscode",
				"headers":    map[string]any{"X-Stainless-OS": "MacOS"},
			},
		},
	}

	// 和线上一样走一遍 JSON：副本是序列化后存进 Redis、选号时再反序列化出来的。
	payload, err := json.Marshal(buildSchedulerMetadataAccount(account))
	require.NoError(t, err)
	var meta service.Account
	require.NoError(t, json.Unmarshal(payload, &meta))

	fp, ready := service.XMClaudeFingerprintFromAccount(&meta)
	require.True(t, ready, "精简副本里必须能读到指纹快照")
	require.Equal(t, "2.1.333", fp.Version)
	require.Equal(t, int64(77), service.XMClaudeSeedAPIKeyID(&meta), "精简副本里必须能读到种子 key ID")
}
