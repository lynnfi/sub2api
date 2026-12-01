# xm 分支：官方 sub2api + 自维护补丁

本仓库 fork 自 [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api)。`xm` 分支 = 官方某个 release tag + 我们的补丁提交（默认分支）。

## 补丁清单

| 提交 | 说明 |
|---|---|
| `feat(gateway): add gateway.claude_oauth_transparent_passthrough switch` | 开关 `GATEWAY_CLAUDE_OAUTH_TRANSPARENT_PASSTHROUGH`（默认 false）。Claude OAuth 账号 + 非 Claude Code 客户端时请求体原样转发（不注入系统提示词/计费块、metadata.user_id、默认字段、工具改名、cache 断点），请求头伪装不变 |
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
ssh root@<ip> 'bash -s' < xm/node-setup.sh                    # 装最新发布版，透传开关打开
ssh root@<ip> 'TAG=v0.2.26-xm.1 PASSTHROUGH=false bash -s' < xm/node-setup.sh
```

脚本把二进制放到 `/opt/sub2api/bin`（挂载进容器），写 `docker-compose.override.yml`，官方 compose 文件不动。之后在后台点"在线更新"就会升级到本仓库的最新 release；二进制在宿主机上，容器重建也不会退回旧版本。回退官方版：删除 override 文件后 `docker compose up -d`。

开启透传时，后台还应关闭会改请求体的功能：请求整流器、Anthropic cache TTL 1h 注入、客户端 dateline 归一化、messages cache_control 改写。
