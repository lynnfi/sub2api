package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadXMClaudeFingerprintGateDefaultsAndEnv(t *testing.T) {
	resetViperWithJWTSecret(t)
	cfg, err := Load()
	require.NoError(t, err)
	require.True(t, cfg.Gateway.ClaudeOAuthFingerprintGate, "指纹门控默认开启")

	resetViperWithJWTSecret(t)
	t.Setenv("GATEWAY_CLAUDE_OAUTH_FINGERPRINT_GATE", "false")
	cfg, err = Load()
	require.NoError(t, err)
	require.False(t, cfg.Gateway.ClaudeOAuthFingerprintGate)
}
