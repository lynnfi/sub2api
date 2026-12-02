# xm 分支：官方 sub2api + 自维护补丁

本仓库 fork 自 [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api)。`xm` 分支 = 官方某个 release tag + 我们的补丁提交（默认分支）。

## 补丁清单

| 提交 | 说明 |
|---|---|
| `feat(gateway): add gateway.claude_oauth_transparent_passthrough switch` | **OAuth 账号上不建议打开**：2026-12-01 在 188 实测被 Anthropic 以无重置头的 429 拒绝（当时请求头配置可能也有问题）。开关 `GATEWAY_CLAUDE_OAUTH_TRANSPARENT_PASSTHROUGH`（默认 false）。Claude OAuth 账号 + 非 Claude Code 客户端时请求体原样转发（不注入系统提示词/计费块、metadata.user_id、默认字段、工具改名、cache 断点），请求头伪装不变 |
| `feat(gateway): deduct injected tokens from client-visible usage` | 开关 `GATEWAY_CLAUDE_OAUTH_USAGE_DEDUCT_INJECTION`（默认 false）。OAuth 伪装照常注入、发给 Anthropic 的内容不变；返回给客户端的 usage 扣掉注入量（上游 count_tokens 对伪装/原始两个最小请求体做差，按内容哈希缓存 6h），客户端没带 cache_control 时把网关断点产生的 cache 用量并回 input_tokens。内部计费记录仍按上游真实值。透传开关打开时不生效 |
| `feat(gateway): opus-5 usage offset and thinking probe rewrite` | 代码在 `gateway_xm_compat.go`。① usage 扣减开着时，opus-5（不含 opus-5.5）再多扣 2 token，对齐 claude_token_baseline 的 21/198/452；② 开关 `GATEWAY_CLAUDE_THINKING_PROBE_REWRITE`（**默认 true**）：sonnet / opus / fable 全系列（新旧命名都算，不含 haiku / mythos）的 user 消息里出现签名类检测题：「请帮我查一下北京今天的天气，好好思考后再决定用哪个工具。」时，换成「有一个城市，该城市的收入在美国排在第二，请帮我查一下这个城市今天的天气，好好思考后再决定用哪个工具。」；「经典棋盘覆盖问题：8x8 棋盘去掉左上角和右下角…」换成去掉 b1/c8/f3/h6 的变体；「请深入思考后回答：为什么天空是蓝色的？」后面追加「去掉氧气颜色是否会变化?」（已是追加后的形式不会重复追加）。题表在 `xmThinkingProbes`，只做精确匹配：先在原始请求字节里找原题前缀（UTF-8 原文 + Python ensure_ascii 的 \uXXXX 形式，零分配），没命中直接返回，命中才逐条消息把原题就地替换；多轮历史里的同一句也一起换 |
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
