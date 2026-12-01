//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type updateRepoRecorderStub struct {
	updateServiceGitHubClientStub
	repo string
}

func (s *updateRepoRecorderStub) FetchLatestRelease(_ context.Context, repo string) (*GitHubRelease, error) {
	s.repo = repo
	return &GitHubRelease{TagName: "v0.2.26-xm.1"}, nil
}

func TestUpdateGitHubRepo_EnvOverride(t *testing.T) {
	t.Setenv("UPDATE_GITHUB_REPO", "")
	require.Equal(t, githubRepo, updateGitHubRepo())

	t.Setenv("UPDATE_GITHUB_REPO", " lynnfi/sub2api ")
	require.Equal(t, "lynnfi/sub2api", updateGitHubRepo())

	client := &updateRepoRecorderStub{}
	svc := NewUpdateService(&updateServiceCacheStub{}, client, "0.2.26", "release")
	info, err := svc.CheckUpdate(context.Background(), true)
	require.NoError(t, err)
	require.Equal(t, "lynnfi/sub2api", client.repo)
	require.True(t, info.HasUpdate, "官方 0.2.26 → 0.2.26-xm.1 视为升级")
}

func TestCompareVersions_XMRevision(t *testing.T) {
	cases := []struct {
		current, latest string
		want            int
	}{
		{"0.2.26", "0.2.26", 0},
		{"0.2.26", "0.2.26-xm.1", -1},
		{"0.2.26-xm.1", "0.2.26-xm.2", -1},
		{"0.2.26-xm.10", "0.2.26-xm.9", 1},
		{"0.2.26-xm.3", "0.2.27-xm.1", -1},
		{"0.2.27-xm.1", "0.2.26-xm.5", 1},
		{"0.2.26-xm.1", "0.2.26-xm.1", 0},
		{"0.2.26-beta", "0.2.26", 0},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, compareVersions(tc.current, tc.latest), "%s vs %s", tc.current, tc.latest)
	}
}
