package repository

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newXMStrictTestCache(t *testing.T) (*gatewayCache, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return NewGatewayCache(client).(*gatewayCache), mr
}

func TestXMStrictSessionClaimAndConfirm(t *testing.T) {
	ctx := context.Background()
	c, mr := newXMStrictTestCache(t)
	const group, key = int64(3), "sid:abc"
	redisKey := buildXMStrictSessionKey(group, key)

	v, err := c.XMStrictGetSession(ctx, group, key)
	require.NoError(t, err)
	require.Empty(t, v)

	// 首次占位
	cur, err := c.XMStrictClaimSession(ctx, group, key, "p:1", nil, time.Hour)
	require.NoError(t, err)
	require.Equal(t, "p:1", cur)
	require.Equal(t, time.Hour, mr.TTL(redisKey))

	// 另一个并发首轮请求：不可覆盖
	cur, err = c.XMStrictClaimSession(ctx, group, key, "p:2", nil, time.Hour)
	require.NoError(t, err)
	require.Equal(t, "p:1", cur)

	// 在账号 1 上失败过：允许覆盖
	cur, err = c.XMStrictClaimSession(ctx, group, key, "p:2", []string{"p:1"}, time.Hour)
	require.NoError(t, err)
	require.Equal(t, "p:2", cur)

	// 别的账号确认不了
	ok, err := c.XMStrictConfirmSession(ctx, group, key, nil, 1, 720*time.Hour)
	require.NoError(t, err)
	require.False(t, ok)

	ok, err = c.XMStrictConfirmSession(ctx, group, key, nil, 2, 720*time.Hour)
	require.NoError(t, err)
	require.True(t, ok)
	v, _ = c.XMStrictGetSession(ctx, group, key)
	require.Equal(t, "c:2", v)
	require.Equal(t, 720*time.Hour, mr.TTL(redisKey))

	// confirmed 不会被 pending 占位覆盖，除非显式可替换
	cur, err = c.XMStrictClaimSession(ctx, group, key, "p:1", []string{"p:2"}, time.Hour)
	require.NoError(t, err)
	require.Equal(t, "c:2", cur)
	cur, err = c.XMStrictClaimSession(ctx, group, key, "p:1", []string{"p:2", "c:2"}, time.Hour)
	require.NoError(t, err)
	require.Equal(t, "p:1", cur)

	// 键过期后确认：直接写 confirmed
	mr.FastForward(2 * time.Hour)
	ok, err = c.XMStrictConfirmSession(ctx, group, key, nil, 5, 720*time.Hour)
	require.NoError(t, err)
	require.True(t, ok)
	v, _ = c.XMStrictGetSession(ctx, group, key)
	require.Equal(t, "c:5", v)

	// 分组隔离
	v, _ = c.XMStrictGetSession(ctx, group+1, key)
	require.Empty(t, v)

	// 带种子指纹的确认：指纹 key 一并指向同一账号
	ok, err = c.XMStrictConfirmSession(ctx, group, "sid:fork-parent", []string{"fx:abc", "fp:abc"}, 7, 720*time.Hour)
	require.NoError(t, err)
	require.True(t, ok)
	v, _ = c.XMStrictGetSession(ctx, group, "fp:abc")
	require.Equal(t, "c:7", v)
	v, _ = c.XMStrictGetSession(ctx, group, "fx:abc")
	require.Equal(t, "c:7", v)
	require.Equal(t, 720*time.Hour, mr.TTL(buildXMStrictSessionKey(group, "fp:abc")))

	// 会话绑在别的账号上时确认失败，指纹也不登记
	ok, err = c.XMStrictConfirmSession(ctx, group, "sid:fork-parent", []string{"fp:def"}, 8, 720*time.Hour)
	require.NoError(t, err)
	require.False(t, ok)
	v, _ = c.XMStrictGetSession(ctx, group, "fp:def")
	require.Empty(t, v)
}
