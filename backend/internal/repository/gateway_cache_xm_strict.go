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

// xm 分支：strict 粘性会话存储（见 service/gateway_xm_strict_sticky.go）。
// 单独的键前缀：官方代码里删除 sticky_session: 的路径碰不到 strict 绑定。
//
//	xm_strict_session:{g}:sid:<id> / fp:<opening> / fx:<lineage>   绑定 "p:<id>" / "c:<id>"
//	xm_strict_session:{g}:rp:<scope>     ZSET 本网关生成的回复指纹（score = 毫秒时间），保留最近 N 条
//	xm_strict_session:{g}:rl:<scope>     LIST 最近 2 条回复的前缀 "<textLen>:<toolID,...>:<prefix>"，新的在前
//
// scope 是对话谱系（十六进制哈希），或带 session_id 会话的 "sid:<id>"。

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

// KEYS[1] fx:<lineage>，之后每个范围两个键 rp、rl。
// ARGV: 1 指纹（空 = 临时前缀，只写前缀）, 2 score(ms), 3 保留条数, 4 前缀条目, 5 TTL 毫秒,
// 6 "c:<账号>", 7 谱系处理（"register" 登记 / "touch" 值等于本账号时续期 / "none"），8.. 每个范围
// 的前缀写法（"R" 覆盖最新一条，即之前写过的临时前缀 / "P" 追加）。
var xmStrictRecordScript = redis.NewScript(`
local ttl = ARGV[5]
local keep = tonumber(ARGV[3])
local n = (#KEYS - 1) / 2
for i = 1, n do
  local rp = KEYS[2 * i]
  local rl = KEYS[2 * i + 1]
  if ARGV[1] ~= '' then
    redis.call('ZADD', rp, ARGV[2], ARGV[1])
    redis.call('ZREMRANGEBYRANK', rp, 0, -(keep + 1))
    redis.call('PEXPIRE', rp, ttl)
  end
  if ARGV[7 + i] == 'R' and redis.call('LLEN', rl) > 0 then
    redis.call('LSET', rl, 0, ARGV[4])
  else
    redis.call('LPUSH', rl, ARGV[4])
    redis.call('LTRIM', rl, 0, 1)
  end
  redis.call('PEXPIRE', rl, ttl)
end
if ARGV[7] == 'register' then
  redis.call('SET', KEYS[1], ARGV[6], 'PX', ttl)
elseif ARGV[7] == 'touch' and redis.call('GET', KEYS[1]) == ARGV[6] then
  redis.call('PEXPIRE', KEYS[1], ttl)
end
return 1
`)

func encodeXMStrictPrefix(p service.XMStrictReplyPrefix) string {
	return strconv.Itoa(p.TextLen) + ":" + strings.Join(p.ToolIDs, ",") + ":" + p.Prefix
}

func decodeXMStrictPrefix(e string) (service.XMStrictReplyPrefix, bool) {
	n, rest, ok := strings.Cut(e, ":")
	if !ok {
		return service.XMStrictReplyPrefix{}, false
	}
	textLen, err := strconv.Atoi(n)
	if err != nil {
		return service.XMStrictReplyPrefix{}, false
	}
	tools, prefix, ok := strings.Cut(rest, ":")
	if !ok {
		return service.XMStrictReplyPrefix{}, false
	}
	p := service.XMStrictReplyPrefix{TextLen: textLen, Prefix: prefix}
	if tools != "" {
		p.ToolIDs = strings.Split(tools, ",")
	}
	return p, true
}

func (c *gatewayCache) xmStrictReady() error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	return nil
}

func (c *gatewayCache) XMStrictGetSession(ctx context.Context, groupID int64, key string) (string, error) {
	if err := c.xmStrictReady(); err != nil {
		return "", err
	}
	v, err := c.rdb.Get(ctx, buildXMStrictSessionKey(groupID, key)).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return v, err
}

func (c *gatewayCache) XMStrictClaimSession(ctx context.Context, groupID int64, key, value string, replaceable []string, ttl time.Duration) (string, error) {
	if err := c.xmStrictReady(); err != nil {
		return "", err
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
	if err := c.xmStrictReady(); err != nil {
		return false, err
	}
	if strings.TrimSpace(key) == "" || accountID <= 0 || ttl <= 0 {
		return false, errors.New("invalid strict session confirm")
	}
	n, err := xmStrictConfirmScript.Run(ctx, c.rdb, []string{buildXMStrictSessionKey(groupID, key)},
		strconv.FormatInt(accountID, 10), ttl.Milliseconds()).Int()
	return n == 1, err
}

func (c *gatewayCache) XMStrictLookup(ctx context.Context, groupID int64, key, lineage string, scopes []string, fingerprints []string) (service.XMStrictLookupResult, error) {
	var res service.XMStrictLookupResult
	if err := c.xmStrictReady(); err != nil {
		return res, err
	}
	type scopeCmds struct {
		hits     []*redis.FloatCmd
		prefixes *redis.StringSliceCmd
	}
	pipe := c.rdb.Pipeline()
	bindingCmd := pipe.Get(ctx, buildXMStrictSessionKey(groupID, key))
	var lineageCmd *redis.StringCmd
	if lineage != "" {
		lineageCmd = pipe.Get(ctx, buildXMStrictSessionKey(groupID, "fx:"+lineage))
	}
	cmds := make([]scopeCmds, len(scopes))
	for i, scope := range scopes {
		rp := buildXMStrictSessionKey(groupID, "rp:"+scope)
		for _, fp := range fingerprints {
			if fp == "" {
				cmds[i].hits = append(cmds[i].hits, nil)
				continue
			}
			cmds[i].hits = append(cmds[i].hits, pipe.ZScore(ctx, rp, fp))
		}
		cmds[i].prefixes = pipe.LRange(ctx, buildXMStrictSessionKey(groupID, "rl:"+scope), 0, 1)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return res, err
	}
	stringOf := func(cmd *redis.StringCmd) (string, error) {
		if cmd == nil {
			return "", nil
		}
		v, err := cmd.Result()
		if errors.Is(err, redis.Nil) {
			return "", nil
		}
		return v, err
	}
	var err error
	if res.Binding, err = stringOf(bindingCmd); err != nil {
		return res, err
	}
	if res.Lineage, err = stringOf(lineageCmd); err != nil {
		return res, err
	}
	res.Scopes = make([]service.XMStrictScopeResult, len(scopes))
	for i, sc := range cmds {
		r := &res.Scopes[i]
		r.Hits = make([]bool, len(sc.hits))
		for j, cmd := range sc.hits {
			if cmd == nil {
				continue
			}
			if _, err := cmd.Result(); err == nil {
				r.Hits[j] = true
			} else if !errors.Is(err, redis.Nil) {
				return res, err
			}
		}
		entries, err := sc.prefixes.Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return res, err
		}
		for _, e := range entries {
			if p, ok := decodeXMStrictPrefix(e); ok {
				r.Prefixes = append(r.Prefixes, p)
			}
		}
	}
	return res, nil
}

func (c *gatewayCache) XMStrictRecordReply(ctx context.Context, groupID int64, rec service.XMStrictReplyRecord, ttl time.Duration, keep int) error {
	if err := c.xmStrictReady(); err != nil {
		return err
	}
	if len(rec.Scopes) == 0 || rec.AccountID <= 0 || ttl <= 0 || keep <= 0 {
		return errors.New("invalid strict reply record")
	}
	lineageMode := "none"
	fxKey := buildXMStrictSessionKey(groupID, "fx:")
	if rec.Lineage != "" {
		fxKey = buildXMStrictSessionKey(groupID, "fx:"+rec.Lineage)
		lineageMode = "touch"
		if rec.RegisterLineage && rec.Fingerprint != "" {
			lineageMode = "register"
		}
	}
	at := rec.At
	if at.IsZero() {
		at = time.Now()
	}
	keys := []string{fxKey}
	args := []any{
		rec.Fingerprint,
		at.UnixMilli(),
		keep,
		encodeXMStrictPrefix(rec.Prefix),
		ttl.Milliseconds(),
		"c:" + strconv.FormatInt(rec.AccountID, 10),
		lineageMode,
	}
	for _, sc := range rec.Scopes {
		keys = append(keys,
			buildXMStrictSessionKey(groupID, "rp:"+sc.Scope),
			buildXMStrictSessionKey(groupID, "rl:"+sc.Scope))
		mode := "P"
		if sc.ReplaceHead {
			mode = "R"
		}
		args = append(args, mode)
	}
	return xmStrictRecordScript.Run(ctx, c.rdb, keys, args...).Err()
}
