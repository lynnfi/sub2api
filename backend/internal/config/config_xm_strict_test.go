package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoadXMStrictStickyDefaultsAndEnv(t *testing.T) {
	resetViperWithJWTSecret(t)
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "*", cfg.Gateway.ClaudeStrictStickyGroups, "默认全部 Claude 分组 strict")
	require.Equal(t, 720*time.Hour, cfg.Gateway.ClaudeStrictStickyTTL)

	resetViperWithJWTSecret(t)
	t.Setenv("GATEWAY_CLAUDE_STRICT_STICKY_GROUPS", "off")
	t.Setenv("GATEWAY_CLAUDE_STRICT_STICKY_TTL", "168h")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, "off", cfg.Gateway.ClaudeStrictStickyGroups)
	require.Equal(t, 168*time.Hour, cfg.Gateway.ClaudeStrictStickyTTL)

	// 空环境变量会被 viper 忽略、回落到默认值：关闭必须写 off。
	resetViperWithJWTSecret(t)
	t.Setenv("GATEWAY_CLAUDE_STRICT_STICKY_GROUPS", "")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, "*", cfg.Gateway.ClaudeStrictStickyGroups)
}
