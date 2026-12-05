# xm 分支：官方 sub2api + 自维护补丁

本仓库 fork 自 [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api)。`xm` 分支 = 官方某个 release tag + 我们的补丁提交（默认分支）。

## 补丁清单

| 提交 | 说明 |
|---|---|
| `feat(gateway): add gateway.claude_oauth_transparent_passthrough switch` | **OAuth 账号上不建议打开**：2026-12-01 在 188 实测被 Anthropic 以无重置头的 429 拒绝（当时请求头配置可能也有问题）。开关 `GATEWAY_CLAUDE_OAUTH_TRANSPARENT_PASSTHROUGH`（默认 false）。Claude OAuth 账号 + 非 Claude Code 客户端时请求体原样转发（不注入系统提示词/计费块、metadata.user_id、默认字段、工具改名、cache 断点），请求头伪装不变 |
| `feat(gateway): deduct injected tokens from client-visible usage` | 开关 `GATEWAY_CLAUDE_OAUTH_USAGE_DEDUCT_INJECTION`（默认 false）。OAuth 伪装照常注入、发给 Anthropic 的内容不变；返回给客户端的 usage 扣掉注入量（上游 count_tokens 对伪装/原始两个最小请求体做差；注入量只取决于"模型 + 注入配置 + 请求形态"（带 / 不带 system 两种常见形态），每种组合测一次后缓存 24 小时，过期后再测一次，不会每个新对话都拿 OAuth 账号调 count_tokens），客户端没带 cache_control 时把网关断点产生的 cache 用量并回 input_tokens。内部计费记录仍按上游真实值。透传开关打开时不生效 |
| `feat(gateway): opus-5 usage offset and thinking probe rewrite` | 代码在 `gateway_xm_compat.go`。① usage 扣减开着时，opus-5（不含 opus-5.5）再多扣 2 token，对齐 claude_token_baseline 的 21/198/452；② 开关 `GATEWAY_CLAUDE_THINKING_PROBE_REWRITE`（**默认 true**）：sonnet / opus / fable 全系列（新旧命名都算，不含 haiku / mythos）的 user 消息里出现签名类检测题：「请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。」时，换成「有一个城市，该城市的收入在美国排在第二，请帮我查一下这个城市今天的天气，好好思考后再决定用哪个工具。」；「经典棋盘覆盖问题：8x8 棋盘去掉左上角和右下角…」换成去掉 b1/c8/f3/h6 的变体；「请深入思考后回答：为什么天空是蓝色的？」后面追加「去掉氧气颜色是否会变化?」（已是追加后的形式不会重复追加）。题表在 `xmThinkingProbes`，只做精确匹配：先在原始请求字节里找原题前缀（UTF-8 原文 + Python ensure_ascii 的 \uXXXX 形式，零分配），没命中直接返回，命中才逐条消息把原题就地替换；多轮历史里的同一句也一起换 |
| `feat(gateway): Claude OAuth fingerprint snapshot from seed key` | 代码在 `xm_claude_fingerprint.go`、`xm_claude_seed_key.go`、`xm_claude_account_testing.go`。开关 `GATEWAY_CLAUDE_OAUTH_FINGERPRINT_GATE`（12-06 起默认 true；未采集快照的账号在采集前对其他流量不可用，关闭需显式设 false）。每个 Claude OAuth / setup-token 账号自动配一个种子 key（专属分组 `xm-seed-<账号ID>`，只含该账号，归首个管理员，创建后不变），只有"种子 key + 通过严格校验的真实 Claude Code 对话请求"能采集账号指纹快照（UA、stainless 头、x-app、cc_entrypoint、是否带 session 头，整份保存在 accounts.extra）。device_id 不取种子电脑的：每个账号建种子 key 时随机生成一个自己的，之后不变，同一台电脑给多个账号做种子也不会共用。首次采集自动完成；之后种子 key 的客户端升级了，快照不会自动跟着升，新版本只记为"待升级"，在后台面板里手动升级。开关打开后：未采集的账号只接受自己种子 key 的 CC 请求；采集后 CC 路径、伪装路径、count_tokens、账号测试、模型同步、用量查询、重置额度统一回放快照（用量查询和重置额度的 UA 是 `claude-code/<快照版本>`）；CC 客户端最多可以比快照落后 5 个补丁版本（快照 2.1.333 → 2.1.328 及以上可用，major.minor 更低的一律不行），再旧的返回 400 要求升级。没有 account_uuid 的账号同样改写 device_id。开关关闭时与官方行为一致，但照常建种子 key、照常采集。后台账号菜单"Claude 指纹"看状态、复制种子 key、手动升级、重置。调度候选过滤读的是精简账号副本，快照和种子 key ID 两个键已加进 `repository.filterSchedulerExtra` 白名单（rebase 官方更新时注意别丢） |
| `fix(gateway): Claude OAuth fingerprint only accepts claude-cli when gate is off` | 代码在 `xm_claude_fingerprint_ua_guard.go`，官方文件不动，只在 `xmResolveOAuthFingerprint` 门控关闭分支换了调用。官方指纹对非 claude-cli 的 UA 只校验形态，第一个打到账号上的脚本（python-requests 等）会把自己的 UA 和 Python SDK 的 stainless 头写成账号的持久身份，之后真实 CC 也升级不回来（188 的 WA-16 就是这样，CC 请求出站一直带着 `python-requests/2.34.2`）。现在：入站 UA 不是合法 claude-cli 时，传给官方函数的请求头清空，只读缓存或用默认指纹新建；读到的缓存 UA 不是 claude-cli（存量污染）时就地修复并回写，保留 ClientID（device_id 不变），其余字段用本次 CC 请求的头，没有就用默认指纹。无开关，门控打开时不经过这里 |
| `feat(gateway): strict sticky sessions` | 代码在 `gateway_xm_strict_sticky.go`（会话 / 选号）、`gateway_xm_strict_anchor.go`（指纹与历史末尾校验）、`gateway_xm_strict_reply.go`（回复记录）、`gateway_xm_strict_compact.go`（压缩请求），以及 `repository/gateway_cache_xm_strict.go`、`handler/gateway_xm_strict_sticky.go`。开关 `GATEWAY_CLAUDE_STRICT_STICKY_GROUPS`（**默认 `*` = 全部 Claude（Anthropic 平台）分组**；`3,5` 只开指定分组；`off` 关闭——设成空值会被 viper 忽略、仍按默认 `*`），`GATEWAY_CLAUDE_STRICT_STICKY_TTL`（默认 `720h`，滑动）。只作用于 `/v1/messages`。**会话 key**：metadata.user_id 的 session_id（或 `X-Claude-Code-Session-Id`）→ `sid:`；没有则不带历史用开场白 `fp:`（API Key ID + UA 产品名 + system 前 1KB + 第一条 user 全部文本块），带历史用对话谱系 `fx:`（开场白 + 第一条 assistant 回复）。**回复记录**：本网关每生成一条回复，在 `message_stop` 转发给客户端之前同步记进 Redis——回复指纹（`rp:`，最近 64 条）和最近 2 条回复的第一个文本块 128 字节明文 + 总长度 + tool_use id（`rl:`）；范围是对话谱系，带 session_id 的再按 `sid:<id>` 记一份；对话第一条回复登记 `fx:<谱系>` → 账号。只记上游实际生成的内容，从不取客户端发来的历史。客户端断开（Esc）时立刻写临时前缀，`message_stop` 再覆盖。**带历史的请求**（宁可错杀）：最后一条 assistant 完整指纹命中 → 放行；有文本 / 工具调用且与最近回复的前缀和 tool_use id 吻合（Esc 半截）→ 放行；没有文本也没有工具调用（思考阶段中断）→ 看倒数第二条（完整指纹或最近两条前缀），已绑定会话第一条回复就被打断时直接放行；其余一律 400「请 /clear 新开会话，或者 /compact 压缩当前会话后继续」，不论 session_id 是否已绑定（切到别的渠道再回来会被拦）。已绑定会话先按 `sid:` 记录校验、再按谱系；没有绑定但谱系校验通过 → fork，接管到谱系账号；绑定账号与谱系账号不一致 → 400；算不出谱系 → 400。**Claude Code 压缩请求**放行：删 thinking、tool_use / tool_result 转文本（截断）、相邻同角色合并，按新会话绑定。**已绑定**只用绑定账号，不 failover；账号短期不可用（≤5 分钟，含 RPM）回 429 + Retry-After，长期不可用回 400 提示新建 session；上游短期错误原样透传。pending + 无历史的请求失败时照常换号改绑；`fp:` + 无历史 + 绑定账号不可用时改绑。官方文件只改钩子：`SelectAccountWithLoadAwareness` 入口 + defer；`gateway_handler.go` 选号前（带 `&body`，压缩请求回写请求体）/ 选号错误 / failover / 成功确认；`gateway_upstream_response.go`、`gateway_anthropic_passthrough.go`、`bedrock_stream.go`、`gateway_bedrock.go` 的回复截取钩子；`gateway_bedrock.go` 流式上游 context 与客户端断开解耦（同主路径）。升级时进行中的会话没有回复记录，会被 400，需要用户新开会话 |
| `feat(update): follow UPDATE_GITHUB_REPO releases with -xm.N revisions` | 后台在线更新从 `UPDATE_GITHUB_REPO` 拉 release；版本比较识别 `-xm.N` 修订号 |
| `ci: xm-release` | `.github/workflows/xm-release.yml` + `xm/` 下的脚本 |

为方便合并官方更新，补丁尽量放在新文件（`*_xm.go`、`gateway_claude_oauth_passthrough.go`），官方文件里只改调用点。

## 自动发版

`xm-release` 工作流每天 09:17（北京时间）运行，也可在 Actions 页面手动触发：

1. 取官方 latest release tag（如 `v0.2.27`）。
2. 如果 `xm` 的基线（`git describe --exclude '*-*'`）不是它，就在 runner 里 `git rebase --onto <官方tag> <基线> xm`（不回推 `xm`）。
3. 跑 `internal/service`、`internal/config`、`internal/repository` 的单测；官方原版也失败的用例忽略。
4. 构建 linux amd64/arm64（前端内嵌），发布 `v<官方版本>-xm.<N>`，附 `checksums.txt`。

同一个官方版本 + 同一个 `xm` 提交只发布一次；`xm` 有新提交时修订号 +1。

失败时 GitHub 会发邮件：
- **退出码 3（rebase 冲突）**：本地 `git fetch upstream --tags && git rebase --onto <新tag> <旧tag> xm`，解决冲突、跑测试后 `git push -f origin xm`，再手动触发工作流。
- **退出码 4（新的测试失败）**：看日志里列出的用例，修补丁后 push。

工作流只在 runner 里 rebase，不回推 `xm`（GITHUB_TOKEN 无权推送改动 workflow 文件的提交）。官方发版后建议找时间在本地 rebase 一次并 push，保持 `xm` 跟官方同步。

官方自带的 workflow（backend-ci / release / security-scan / cla）在本仓库已禁用。

## 节点

```bash
ssh root@<ip> 'bash -s' < xm/node-setup.sh                    # 装最新发布版，两个开关都关
ssh root@<ip> 'DEDUCT=true bash -s' < xm/node-setup.sh        # 打开 usage 扣减
```

脚本把二进制放到 `/opt/sub2api/bin`（挂载进容器），写 `docker-compose.override.yml`，官方 compose 文件不动。之后在后台点"在线更新"就会升级到本仓库的最新 release；二进制在宿主机上，容器重建也不会退回旧版本。回退官方版：删除 override 文件后 `docker compose up -d`。

开关是环境变量，改 override 后要 `docker compose up -d sub2api`（restart 不会重新读环境变量）。开启透传时，后台还应关闭会改请求体的功能：请求整流器、Anthropic cache TTL 1h 注入、客户端 dateline 归一化、messages cache_control 改写。

### Claude 指纹门控上线步骤

开关默认打开：所有还没采集到快照的 Claude OAuth 账号只接受自己种子 key 的 Claude Code 请求，对其他流量就是不可用（调度时跳过，全部未就绪时 503）。新账号加进来后要先采集才能接流量：

1. 节点升级到带本补丁的版本。注意 `node-setup.sh` 生成的 override 会显式写 `GATEWAY_CLAUDE_OAUTH_FINGERPRINT_GATE`（默认 true）；要临时关闭用 `FPGATE=false`，或手动把 override 里的值改成 false。
2. 后台账号列表 → 每个 Claude OAuth 账号的操作菜单 →"Claude 指纹"：首次打开会自动创建种子分组和种子 key。把 key 发给这个账号的使用者，配到他的 Claude Code（VSCode 或 CLI）里正常对话一次，面板变成"指纹已就绪"，账号开始接其他流量。
3. 想先采集、不中断服务时，可以先在 override 里设 `GATEWAY_CLAUDE_OAUTH_FINGERPRINT_GATE=false` 后 `docker compose up -d sub2api`，所有账号就绪后再改回 true（关闭时照常建种子 key、照常采集）。
4. 种子 key 的使用者升级 Claude Code 后，快照不会自动变，面板里会出现"升级指纹到 x.y.z"按钮。点之前先确认其他使用者的客户端版本：升级后比新快照落后超过 5 个补丁版本的客户端会收到 400。要换使用者/换机器时在面板里"重置指纹"，再用种子 key 采一次。
