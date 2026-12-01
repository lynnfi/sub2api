package service

import (
	"os"
	"strconv"
	"strings"
)

// updateGitHubRepo 返回在线更新使用的 GitHub 仓库（owner/name）。
// 环境变量 UPDATE_GITHUB_REPO 可覆盖为自维护的发布仓库，未设置时使用官方仓库。
func updateGitHubRepo() string {
	if repo := strings.TrimSpace(os.Getenv("UPDATE_GITHUB_REPO")); repo != "" {
		return repo
	}
	return githubRepo
}

// xmVersionSuffix 是自维护发布的版本后缀：v<官方版本>-xm.<修订号>，例如 v0.2.27-xm.2。
const xmVersionSuffix = "-xm."

// xmVersionRevision 返回版本号里 -xm.N 的 N；没有该后缀（官方版本）时返回 0。
func xmVersionRevision(v string) int {
	idx := strings.Index(v, xmVersionSuffix)
	if idx < 0 {
		return 0
	}
	n, err := strconv.Atoi(v[idx+len(xmVersionSuffix):])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// compareXMRevision 在 major.minor.patch 相同时比较 -xm.N 修订号，
// 让同一官方版本上的补丁更新（xm.1 → xm.2）也能被识别为新版本。
func compareXMRevision(current, latest string) int {
	a, b := xmVersionRevision(current), xmVersionRevision(latest)
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
