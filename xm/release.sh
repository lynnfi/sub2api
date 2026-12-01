#!/usr/bin/env bash
# xm/release.sh —— 跟随官方发版：把 xm 分支上的补丁 rebase 到官方最新 release tag，
# 测试、构建，发布为 v<官方版本>-xm.<修订号>，供 sub2api 后台"在线更新"使用
# （节点设置 UPDATE_GITHUB_REPO=lynnfi/sub2api）。
#
# 子命令：
#   prepare  决定版本 → rebase → 测试 → 构建二进制，结果写到 $GITHUB_OUTPUT
#   publish  创建 GitHub Release（tar.gz + checksums.txt）
#
# 环境变量：GH_TOKEN（必需）、UP_TAG（指定官方 tag，默认官方 latest release）、
#           FORCE=true（xm 没变也发新修订号）
# 退出码：3 = rebase 冲突，需要人工在本地 rebase xm 后 push；4 = 补丁引入了新的测试失败
set -euo pipefail

UPSTREAM_REPO="${UPSTREAM_REPO:-Wei-Shaw/sub2api}"
XM_BRANCH="${XM_BRANCH:-xm}"
REPO="${GITHUB_REPOSITORY:-lynnfi/sub2api}"
WORK="${XM_WORK:-${RUNNER_TEMP:-/tmp}/xm-release}"
OUT="${GITHUB_OUTPUT:-/dev/stderr}"
TEST_PKGS=(./internal/service/ ./internal/config/ ./internal/repository/)
ARCHES=(amd64 arm64)

log() { echo "[xm-release] $*" >&2; }
out() { echo "$1=$2" >>"$OUT"; }

failed_tests() { grep -oE '^--- FAIL: [A-Za-z0-9_]+' "$1" | awk '{print $3}' | sort -u || true; }

run_tests() { # <tree> [-run pattern]
	(cd "$1/backend" && go test -tags unit "${TEST_PKGS[@]}" -count=1 ${2:+-run "$2"}) >"$3" 2>&1
}

# 只拦截补丁引入的失败：失败用例先重跑一次排除偶发，再在官方原版上跑，原版也失败的忽略。
test_tree() { # <src> <up_tag>
	local src=$1 up_tag=$2
	if run_tests "$src" "" "$WORK/test.log"; then
		log "测试通过"
		return 0
	fi
	if grep -qE '\[(build|setup) failed\]' "$WORK/test.log"; then
		grep -E 'FAIL|\.go:[0-9]+' "$WORK/test.log" | head -40 >&2
		log "编译失败"
		exit 4
	fi
	local failed pattern still upstream_failed new
	failed=$(failed_tests "$WORK/test.log")
	if [ -z "$failed" ]; then
		tail -60 "$WORK/test.log" >&2
		log "测试失败但没有解析出用例名"
		exit 4
	fi
	pattern="^($(paste -sd'|' <<<"$failed"))\$"
	if run_tests "$src" "$pattern" "$WORK/rerun.log"; then
		log "偶发失败，重跑通过：$(paste -sd' ' <<<"$failed")"
		return 0
	fi
	still=$(failed_tests "$WORK/rerun.log")
	git worktree add --detach "$WORK/upstream" "$up_tag" >/dev/null
	run_tests "$WORK/upstream" "^($(paste -sd'|' <<<"$still"))\$" "$WORK/upstream.log" || true
	upstream_failed=$(failed_tests "$WORK/upstream.log")
	new=$(comm -23 <(echo "$still") <(echo "$upstream_failed"))
	if [ -n "$new" ]; then
		grep -A20 -E "^--- FAIL: ($(paste -sd'|' <<<"$new"))" "$WORK/rerun.log" | head -80 >&2
		log "补丁引入的新失败：$(paste -sd' ' <<<"$new")"
		exit 4
	fi
	log "以下失败在官方 $up_tag 上同样存在，忽略：$(paste -sd' ' <<<"$still")"
}

build() { # <src> <version> <commit>
	local src=$1 version=$2 commit=$3 date
	date=$(date -u +%Y-%m-%dT%H:%M:%SZ)
	(cd "$src/frontend" && pnpm install --frozen-lockfile && pnpm run build) >&2
	for arch in "${ARCHES[@]}"; do
		mkdir -p "$WORK/pkg/$arch"
		(cd "$src/backend" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -tags embed -trimpath \
			-ldflags "-s -w -X main.Version=$version -X main.Commit=$commit -X main.Date=$date -X main.BuildType=release" \
			-o "$WORK/pkg/$arch/sub2api" ./cmd/server)
		tar -C "$WORK/pkg/$arch" -czf "$WORK/dist/sub2api_${version}_linux_${arch}.tar.gz" sub2api
	done
	if [ "$(uname -m)" = "x86_64" ]; then
		"$WORK/pkg/amd64/sub2api" -version >&2 || true
	fi
	(cd "$WORK/dist" && sha256sum ./*.tar.gz | sed 's# \./# #' >checksums.txt && cat checksums.txt >&2)
}

prepare() {
	rm -rf "$WORK"
	git worktree prune
	mkdir -p "$WORK/dist"
	git remote get-url upstream >/dev/null 2>&1 || git remote add upstream "https://github.com/$UPSTREAM_REPO.git"
	git fetch --quiet --no-tags upstream '+refs/tags/*:refs/tags/*'
	git fetch --quiet origin "+refs/heads/$XM_BRANCH:refs/remotes/origin/$XM_BRANCH"

	local xm_sha up_tag base_tag
	xm_sha=$(git rev-parse "origin/$XM_BRANCH")
	up_tag="${UP_TAG:-}"
	[ -n "$up_tag" ] || up_tag=$(gh api "repos/$UPSTREAM_REPO/releases/latest" --jq .tag_name)
	base_tag=$(git describe --tags --abbrev=0 --match 'v[0-9]*' --exclude '*-*' "$xm_sha")
	if [ "$up_tag" != "$base_tag" ] && git merge-base --is-ancestor "$up_tag" "$base_tag"; then
		log "官方 $up_tag 比 xm 的基线 $base_tag 旧，按基线构建"
		up_tag=$base_tag
	fi
	log "官方=$up_tag xm基线=$base_tag xm=$xm_sha"

	local last_n=0 last_tag="" t n
	while read -r t; do
		n=${t##*-xm.}
		[[ "$n" =~ ^[0-9]+$ ]] || continue
		if ((n > last_n)); then last_n=$n last_tag=$t; fi
	done < <(gh release list -R "$REPO" --limit 100 --json tagName --jq '.[].tagName' | grep -F "${up_tag}-xm." || true)
	if [ -n "$last_tag" ] && [ "${FORCE:-false}" != "true" ] &&
		gh release view "$last_tag" -R "$REPO" --json body --jq .body | grep -qF "xm-commit: $xm_sha"; then
		log "$last_tag 已经包含 xm@${xm_sha:0:8}，无需发布"
		out skip true
		return 0
	fi
	local version="${up_tag#v}-xm.$((last_n + 1))"
	log "准备发布 v$version"

	local src="$WORK/src"
	git worktree add --detach "$src" "$xm_sha" >/dev/null
	if [ "$base_tag" != "$up_tag" ]; then
		if ! git -C "$src" -c user.name=xm-release -c user.email=xm-release@users.noreply.github.com \
			rebase --onto "$up_tag" "$base_tag" >&2; then
			log "rebase 冲突（$base_tag → $up_tag），冲突文件："
			git -C "$src" diff --name-only --diff-filter=U >&2 || true
			git -C "$src" rebase --abort || true
			log "处理办法：本地 git rebase --onto $up_tag $base_tag $XM_BRANCH，解决冲突后 git push -f origin $XM_BRANCH"
			exit 3
		fi
	fi

	test_tree "$src" "$up_tag"
	build "$src" "$version" "${xm_sha:0:8}"

	{
		echo "基于官方 [$up_tag](https://github.com/$UPSTREAM_REPO/releases/tag/$up_tag)，叠加 \`$XM_BRANCH\` 分支补丁。"
		echo
		echo '```'
		echo "upstream: $up_tag"
		echo "xm-base: $base_tag"
		echo "xm-commit: $xm_sha"
		echo '```'
		echo
		echo "### 补丁"
		git -C "$src" log --reverse --format='- %s' "$up_tag..HEAD"
		echo
		echo "### 官方更新说明"
		gh release view "$up_tag" -R "$UPSTREAM_REPO" --json body --jq .body || true
	} >"$WORK/notes.md"

	out skip false
	out version "$version"
	out xm_sha "$xm_sha"
	out up_tag "$up_tag"
}

publish() {
	: "${VERSION:?}" "${XM_SHA:?}"
	gh release create "v$VERSION" -R "$REPO" --target "$XM_SHA" --title "Sub2API $VERSION" \
		--notes-file "$WORK/notes.md" --latest "$WORK"/dist/*
}

case "${1:-}" in
prepare) prepare ;;
publish) publish ;;
*)
	echo "usage: $0 prepare|publish" >&2
	exit 2
	;;
esac
