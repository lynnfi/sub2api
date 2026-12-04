package repository

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

// xm 分支：strict 粘性会话绑定（见 service/gateway_xm_strict_sticky.go）。
// 单独的键前缀：官方代码里删除 sticky_session: 的路径碰不到 strict 绑定。

const xmStrictSessionPrefix = "xm_strict_session:"

var _ service.XMStrictSessionStore = (*gatewayCache)(nil)

func buildXMStrictSessionKey(groupID int64, key string) string {
	return fmt.Sprintf("%s%d:%s", xmStrictSessionPrefix, groupID, key)
}

// ARGV[1] 新值，ARGV[2] TTL 毫秒，ARGV[3..] 可覆盖的旧值。返回操作后的当前值。
var xmStrictClaimScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur == false then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return ARGV[1]
end
if cur == ARGV[1] then
  return cur
end
for i = 3, #ARGV do
  if cur == ARGV[i] then
    redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
    return ARGV[1]
  end
end
return cur
`)

// ARGV[1] 账号 ID，ARGV[2] TTL 毫秒。键不存在或属于该账号时写成 confirmed。
var xmStrictConfirmScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur == false or cur == ('p:' .. ARGV[1]) or cur == ('c:' .. ARGV[1]) then
  redis.call('SET', KEYS[1], 'c:' .. ARGV[1], 'PX', ARGV[2])
  return 1
end
return 0
`)

func (c *gatewayCache) XMStrictGetSession(ctx context.Context, groupID int64, key string) (string, error) {
	if c == nil || c.rdb == nil {
		return "", errors.New("gateway cache unavailable")
	}
	v, err := c.rdb.Get(ctx, buildXMStrictSessionKey(groupID, key)).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return v, err
}

func (c *gatewayCache) XMStrictClaimSession(ctx context.Context, groupID int64, key, value string, replaceable []string, ttl time.Duration) (string, error) {
	if c == nil || c.rdb == nil {
		return "", errors.New("gateway cache unavailable")
	}
	if strings.TrimSpace(key) == "" || value == "" || ttl <= 0 {
		return "", errors.New("invalid strict session claim")
	}
	args := make([]any, 0, 2+len(replaceable))
	args = append(args, value, ttl.Milliseconds())
	for _, r := range replaceable {
		args = append(args, r)
	}
	return xmStrictClaimScript.Run(ctx, c.rdb, []string{buildXMStrictSessionKey(groupID, key)}, args...).Text()
}

func (c *gatewayCache) XMStrictConfirmSession(ctx context.Context, groupID int64, key string, accountID int64, ttl time.Duration) (bool, error) {
	if c == nil || c.rdb == nil {
		return false, errors.New("gateway cache unavailable")
	}
	if strings.TrimSpace(key) == "" || accountID <= 0 || ttl <= 0 {
		return false, errors.New("invalid strict session confirm")
	}
	n, err := xmStrictConfirmScript.Run(ctx, c.rdb, []string{buildXMStrictSessionKey(groupID, key)},
		strconv.FormatInt(accountID, 10), ttl.Milliseconds()).Int()
	return n == 1, err
}
