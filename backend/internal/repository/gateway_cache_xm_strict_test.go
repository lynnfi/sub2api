package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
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
	ok, err := c.XMStrictConfirmSession(ctx, group, key, 1, 720*time.Hour)
	require.NoError(t, err)
	require.False(t, ok)

	ok, err = c.XMStrictConfirmSession(ctx, group, key, 2, 720*time.Hour)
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
	ok, err = c.XMStrictConfirmSession(ctx, group, key, 5, 720*time.Hour)
	require.NoError(t, err)
	require.True(t, ok)
	v, _ = c.XMStrictGetSession(ctx, group, key)
	require.Equal(t, "c:5", v)

	// 分组隔离
	v, _ = c.XMStrictGetSession(ctx, group+1, key)
	require.Empty(t, v)
}

func TestXMStrictRecordReplyAndLookup(t *testing.T) {
	ctx := context.Background()
	c, mr := newXMStrictTestCache(t)
	const group, lineage, sid = int64(3), "abc", "sid:s1"
	ttl := 720 * time.Hour
	base := time.Unix(1_800_000_000, 0)
	scopes := func(replace bool) []service.XMStrictRecordScope {
		return []service.XMStrictRecordScope{{Scope: sid, ReplaceHead: replace}, {Scope: lineage, ReplaceHead: replace}}
	}

	// 对话第一条回复：登记谱系。
	require.NoError(t, c.XMStrictRecordReply(ctx, group, service.XMStrictReplyRecord{
		Lineage: lineage, Scopes: scopes(false), Fingerprint: "f1",
		Prefix:    service.XMStrictReplyPrefix{TextLen: 10, Prefix: "Hi there!!"},
		AccountID: 7, RegisterLineage: true, At: base,
	}, ttl, 3))
	for i, fp := range []string{"f2", "f3", "f4"} {
		require.NoError(t, c.XMStrictRecordReply(ctx, group, service.XMStrictReplyRecord{
			Lineage: lineage, Scopes: scopes(false), Fingerprint: fp,
			Prefix:    service.XMStrictReplyPrefix{TextLen: 20 + i, ToolIDs: []string{"toolu_" + fp}, Prefix: "reply " + fp},
			AccountID: 7, At: base.Add(time.Duration(i+1) * time.Second),
		}, ttl, 3))
	}

	res, err := c.XMStrictLookup(ctx, group, sid, lineage, []string{sid, lineage}, []string{"f4", "f1", ""})
	require.NoError(t, err)
	require.Empty(t, res.Binding)
	require.Equal(t, "c:7", res.Lineage)
	require.Len(t, res.Scopes, 2)
	for _, r := range res.Scopes {
		require.Equal(t, []bool{true, false, false}, r.Hits, "只保留最近 3 条，f1 已被裁掉")
		require.Equal(t, []service.XMStrictReplyPrefix{
			{TextLen: 22, ToolIDs: []string{"toolu_f4"}, Prefix: "reply f4"},
			{TextLen: 21, ToolIDs: []string{"toolu_f3"}, Prefix: "reply f3"},
		}, r.Prefixes, "前缀只留最近两条，新的在前")
	}
	require.Equal(t, ttl, mr.TTL(buildXMStrictSessionKey(group, "fx:"+lineage)))

	// 临时前缀（客户端断开）：只写前缀；完整回复到来时覆盖它，上一条前缀保留。
	require.NoError(t, c.XMStrictRecordReply(ctx, group, service.XMStrictReplyRecord{
		Lineage: lineage, Scopes: scopes(false), Prefix: service.XMStrictReplyPrefix{TextLen: 5, Prefix: "parti"}, AccountID: 7, At: base,
	}, ttl, 3))
	require.NoError(t, c.XMStrictRecordReply(ctx, group, service.XMStrictReplyRecord{
		Lineage: lineage, Scopes: scopes(true), Fingerprint: "f5", Prefix: service.XMStrictReplyPrefix{TextLen: 50, Prefix: "partial reply"}, AccountID: 7, At: base.Add(9 * time.Second),
	}, ttl, 3))
	res, err = c.XMStrictLookup(ctx, group, sid, lineage, []string{sid}, []string{"f5"})
	require.NoError(t, err)
	require.Equal(t, []bool{true}, res.Scopes[0].Hits)
	require.Equal(t, []service.XMStrictReplyPrefix{
		{TextLen: 50, Prefix: "partial reply"},
		{TextLen: 22, ToolIDs: []string{"toolu_f4"}, Prefix: "reply f4"},
	}, res.Scopes[0].Prefixes)

	// 谱系已被别的账号登记：非首条回复不改写、不续期。
	mr.Set(buildXMStrictSessionKey(group, "fx:other"), "c:9")
	mr.SetTTL(buildXMStrictSessionKey(group, "fx:other"), time.Hour)
	require.NoError(t, c.XMStrictRecordReply(ctx, group, service.XMStrictReplyRecord{
		Lineage: "other", Scopes: []service.XMStrictRecordScope{{Scope: "other"}}, Fingerprint: "x", AccountID: 7, At: base,
	}, ttl, 3))
	v, _ := c.XMStrictGetSession(ctx, group, "fx:other")
	require.Equal(t, "c:9", v)
	require.Equal(t, time.Hour, mr.TTL(buildXMStrictSessionKey(group, "fx:other")))

	// 前缀里含冒号也能还原；没有谱系也能只按会话范围记录。
	require.NoError(t, c.XMStrictRecordReply(ctx, group, service.XMStrictReplyRecord{
		Scopes: []service.XMStrictRecordScope{{Scope: "sid:s2"}}, Fingerprint: "y",
		Prefix: service.XMStrictReplyPrefix{TextLen: 5, Prefix: "a:b:c"}, AccountID: 7, At: base,
	}, ttl, 3))
	res, err = c.XMStrictLookup(ctx, group, "sid:s2", "", []string{"sid:s2"}, []string{"y"})
	require.NoError(t, err)
	require.Empty(t, res.Lineage)
	require.Equal(t, []service.XMStrictReplyPrefix{{TextLen: 5, Prefix: "a:b:c"}}, res.Scopes[0].Prefixes)
}
