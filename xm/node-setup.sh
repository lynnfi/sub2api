#!/usr/bin/env bash
# 把用官方 compose 部署在 /opt/sub2api 的节点切换到 lynnfi/sub2api 发布版。在节点上以 root 运行：
#   ssh root@<ip> 'bash -s' < xm/node-setup.sh
#   ssh root@<ip> 'TAG=v0.2.26-xm.3 DEDUCT=true bash -s' < xm/node-setup.sh
#
# 做的事：
#   1. 从 GitHub Release 下载二进制，校验 sha256，放到 /opt/sub2api/bin/sub2api
#   2. 写 docker-compose.override.yml：容器改跑 /app/bin/sub2api（宿主机目录挂载，
#      后台"在线更新"替换的二进制在容器重建后仍然保留，不会退回镜像里的旧版本），
#      并设置 UPDATE_GITHUB_REPO、usage 扣减开关（DEDUCT）、透传开关（PASSTHROUGH）
#      、Claude 指纹门控开关（FPGATE，默认 true，"false" 关闭）和 strict 粘性会话分组（STRICT_GROUPS，默认 "*" 全部 Claude 分组，"3,5" 指定分组，"off" 关闭）
#   3. docker compose up -d，等健康检查通过
# 官方 compose 文件不动；之后升级在后台点"在线更新"即可。
set -euo pipefail

DIR="${DIR:-/opt/sub2api}"
REPO="${REPO:-lynnfi/sub2api}"
TAG="${TAG:-}"
DEDUCT="${DEDUCT:-false}"
PASSTHROUGH="${PASSTHROUGH:-false}"
FPGATE="${FPGATE:-true}"
STRICT_GROUPS="${STRICT_GROUPS:-*}"
OVERRIDE="$DIR/docker-compose.override.yml"
MARKER="# managed-by: xm/node-setup.sh"

log() { echo "[xm-node-setup] $*" >&2; }

cd "$DIR"
[ -f docker-compose.yml ] || { log "$DIR 下没有 docker-compose.yml"; exit 1; }
if [ -f "$OVERRIDE" ] && ! grep -qF "$MARKER" "$OVERRIDE"; then
	log "$OVERRIDE 已存在且不是本脚本生成的，请手动合并以下内容后重跑（或先移走它）："
	log "  services.sub2api.command: [\"/app/bin/sub2api\"]"
	log "  services.sub2api.volumes: [\"./bin:/app/bin\"]"
	log "  services.sub2api.environment: UPDATE_GITHUB_REPO=$REPO, GATEWAY_CLAUDE_OAUTH_USAGE_DEDUCT_INJECTION=$DEDUCT, GATEWAY_CLAUDE_OAUTH_TRANSPARENT_PASSTHROUGH=$PASSTHROUGH, GATEWAY_CLAUDE_OAUTH_FINGERPRINT_GATE=$FPGATE, GATEWAY_CLAUDE_STRICT_STICKY_GROUPS=$STRICT_GROUPS"
	exit 1
fi

case "$(uname -m)" in
x86_64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) log "不支持的架构 $(uname -m)"; exit 1 ;;
esac

if [ -n "$TAG" ]; then
	api="https://api.github.com/repos/$REPO/releases/tags/$TAG"
else
	api="https://api.github.com/repos/$REPO/releases/latest"
fi
release_json=$(curl -fsSL --retry 5 "$api")
tag=$(grep -o '"tag_name": *"[^"]*"' <<<"$release_json" | head -n1 | cut -d'"' -f4)
[ -n "$tag" ] || { log "取不到 release：$api"; exit 1; }
ver="${tag#v}"
pkg="sub2api_${ver}_linux_${arch}.tar.gz"
base="https://github.com/$REPO/releases/download/$tag"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL --retry 5 -o "$tmp/$pkg" "$base/$pkg"
curl -fsSL --retry 5 -o "$tmp/checksums.txt" "$base/checksums.txt"
expected=$(awk -v f="$pkg" '$2 == f {print $1}' "$tmp/checksums.txt")
actual=$(sha256sum "$tmp/$pkg" | awk '{print $1}')
[ -n "$expected" ] && [ "$expected" = "$actual" ] || { log "sha256 不匹配：expected=$expected actual=$actual"; exit 1; }
tar -xzf "$tmp/$pkg" -C "$tmp" sub2api

mkdir -p bin
[ -f bin/sub2api ] && cp -p bin/sub2api bin/sub2api.prev
install -m 0755 "$tmp/sub2api" bin/sub2api.new
mv -f bin/sub2api.new bin/sub2api
chown -R 1000:1000 bin
log "已安装 $tag ($arch)，sha256 $actual"

cat >"$OVERRIDE" <<EOF
$MARKER
# 使用 $REPO 发布版：二进制在宿主机 ./bin，后台在线更新从 $REPO 拉取。
# 回退官方版：删除本文件后 docker compose up -d。
services:
  sub2api:
    command: ["/app/bin/sub2api"]
    volumes:
      - ./bin:/app/bin
    environment:
      - UPDATE_GITHUB_REPO=$REPO
      - GATEWAY_CLAUDE_OAUTH_USAGE_DEDUCT_INJECTION=$DEDUCT
      - GATEWAY_CLAUDE_OAUTH_TRANSPARENT_PASSTHROUGH=$PASSTHROUGH
      - GATEWAY_CLAUDE_OAUTH_FINGERPRINT_GATE=$FPGATE
      - GATEWAY_CLAUDE_STRICT_STICKY_GROUPS=$STRICT_GROUPS
EOF

# 必须强制重建：override 没变时 up -d 不会重启容器，进程仍跑内存里的旧二进制
docker compose up -d --force-recreate --no-deps sub2api >&2
for _ in $(seq 1 60); do
	status=$(docker inspect -f '{{.State.Health.Status}}' sub2api 2>/dev/null || true)
	if [ "$status" = "healthy" ]; then
		pid=$(docker inspect -f '{{.State.Pid}}' sub2api)
		running=$(sha256sum "/proc/$pid/exe" | awk '{print $1}')
		ondisk=$(sha256sum bin/sub2api | awk '{print $1}')
		if [ "$running" != "$ondisk" ]; then
			log "容器在跑的二进制（$running）不是刚装的 bin/sub2api（$ondisk）"
			exit 1
		fi
		log "sub2api healthy，运行中的是 $tag：$(bin/sub2api -version 2>&1 | grep -o 'Sub2API [^ ]* (commit: [^,]*' || true)"
		exit 0
	fi
	sleep 3
done
log "180 秒内健康检查未通过，看 docker compose logs sub2api"
exit 1
