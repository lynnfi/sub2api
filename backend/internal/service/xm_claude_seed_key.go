package service

// Claude OAuth 账号的种子 key（xm 补丁，配合 xm_claude_fingerprint.go）。
//
// 每个 Claude OAuth/SetupToken 账号配一个专属分组（只含本账号、专属分组）和一个绑定该分组的
// API key，归属首个管理员。账号指纹快照只能由这个 key 发来的真实 Claude Code 请求写入。
// 新建账号时自动创建；老账号在后台打开"Claude 指纹"面板时按需创建。创建后不再变动
// （key 被删时下次打开面板会补建）。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"unicode/utf8"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// XMClaudeFingerprintStatus 后台"Claude 指纹"面板的数据。
type XMClaudeFingerprintStatus struct {
	AccountID   int64                `json:"account_id"`
	GateEnabled bool                 `json:"gate_enabled"`
	Ready       bool                 `json:"ready"`
	Fingerprint *XMClaudeFingerprint `json:"fingerprint,omitempty"`
	// MinAllowedVersion 当前快照下允许的最低 Claude Code 版本（最多落后 MaxPatchLag 个补丁版本）。
	MinAllowedVersion string `json:"min_allowed_version,omitempty"`
	MaxPatchLag       int    `json:"max_patch_lag"`
	// Pending 种子 key 的客户端已经用上、但还没手动升级的新版本快照；PendingMinAllowedVersion
	// 是升级之后的最低可用版本（升级前给管理员看影响面）。
	Pending                  *XMClaudeFingerprint `json:"pending,omitempty"`
	PendingMinAllowedVersion string               `json:"pending_min_allowed_version,omitempty"`
	ClientID                 string               `json:"client_id"`
	SeedAPIKeyID             int64                `json:"seed_api_key_id"`
	SeedAPIKey               string               `json:"seed_api_key,omitempty"`
	SeedAPIKeyName           string               `json:"seed_api_key_name,omitempty"`
	SeedGroupID              int64                `json:"seed_group_id"`
	SeedGroupName            string               `json:"seed_group_name,omitempty"`
}

// XMClaudeSeedAdmin 后台 handler 通过类型断言使用，避免改动 AdminService 接口（测试桩很多）。
type XMClaudeSeedAdmin interface {
	XMGetClaudeFingerprintStatus(ctx context.Context, accountID int64) (*XMClaudeFingerprintStatus, error)
	XMResetClaudeFingerprint(ctx context.Context, accountID int64) (*XMClaudeFingerprintStatus, error)
	XMUpgradeClaudeFingerprint(ctx context.Context, accountID int64) (*XMClaudeFingerprintStatus, error)
}

var xmClaudeSeedEnsureMu sync.Mutex

var xmClaudeManagedExtraKeys = []string{
	XMClaudeFingerprintExtraKey,
	XMClaudeSeedAPIKeyExtraKey,
	XMClaudeSeedGroupExtraKey,
	XMClaudeClientIDExtraKey,
	XMClaudeFingerprintPendingExtraKey,
}

// xmStripClaudeManagedExtra 删除表单 / 批量更新 / 导入里带进来的指纹相关字段，
// 这些字段只能由采集逻辑与种子 key 创建逻辑写入，防止伪造快照或换掉种子 key。
func xmStripClaudeManagedExtra(extra map[string]any) map[string]any {
	for _, key := range xmClaudeManagedExtraKeys {
		delete(extra, key)
	}
	return extra
}

// xmPreserveClaudeManagedExtra 账号编辑整体替换 extra 时保留原有的指纹字段。
func xmPreserveClaudeManagedExtra(account *Account, extra map[string]any) map[string]any {
	extra = xmStripClaudeManagedExtra(extra)
	if account == nil || account.Extra == nil {
		return extra
	}
	for _, key := range xmClaudeManagedExtraKeys {
		if v, ok := account.Extra[key]; ok {
			if extra == nil {
				extra = map[string]any{}
			}
			extra[key] = v
		}
	}
	return extra
}

// xmKeepClaudeSeedGroup 改分组时始终保留种子分组（否则种子 key 就到不了这个账号）。
func xmKeepClaudeSeedGroup(account *Account, groupIDs []int64) []int64 {
	seedGroupID := XMClaudeSeedGroupID(account)
	if seedGroupID <= 0 {
		return groupIDs
	}
	for _, id := range groupIDs {
		if id == seedGroupID {
			return groupIDs
		}
	}
	return append(append([]int64(nil), groupIDs...), seedGroupID)
}

// xmKeepClaudeSeedGroupChecked 同 xmKeepClaudeSeedGroup，但种子分组已被删除时不再补回
// （否则账号编辑会因分组不存在而失败；面板打开时会重建种子分组）。
func (s *adminServiceImpl) xmKeepClaudeSeedGroupChecked(ctx context.Context, account *Account, groupIDs []int64) []int64 {
	seedGroupID := XMClaudeSeedGroupID(account)
	if seedGroupID <= 0 {
		return groupIDs
	}
	if g, err := s.groupRepo.GetByID(ctx, seedGroupID); err != nil || g == nil {
		return groupIDs
	}
	return xmKeepClaudeSeedGroup(account, groupIDs)
}

func (s *adminServiceImpl) xmKeepClaudeSeedGroupByID(ctx context.Context, accountID int64, groupIDs []int64) []int64 {
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return groupIDs
	}
	return s.xmKeepClaudeSeedGroupChecked(ctx, account, groupIDs)
}

func xmAccountGroupIDs(account *Account) []int64 {
	ids := append([]int64(nil), account.GroupIDs...)
	if len(ids) == 0 {
		for _, ag := range account.AccountGroups {
			ids = append(ids, ag.GroupID)
		}
	}
	return ids
}

func xmContainsInt64(ids []int64, id int64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// xmEnsureClaudeSeedKeyAsync 新建账号后在后台补建种子 key（失败时面板打开会再试）。
func (s *adminServiceImpl) xmEnsureClaudeSeedKeyAsync(account *Account) {
	if account == nil || !account.IsAnthropicOAuthOrSetupToken() {
		return
	}
	accountID := account.ID
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("xm_claude_seed_key_panic", "account_id", accountID, "recover", r)
			}
		}()
		if _, err := s.xmEnsureClaudeSeedKey(context.Background(), accountID); err != nil {
			slog.Warn("xm_claude_seed_key_create_failed", "account_id", accountID, "error", err)
		}
	}()
}

// xmEnsureClaudeSeedKey 幂等且自修复：种子分组、账号绑定、管理员可用分组、种子 key 缺哪个补哪个。
// 种子 key 一旦存在就不换；分组被误删时重建分组并把同一个 key 改绑过去。
func (s *adminServiceImpl) xmEnsureClaudeSeedKey(ctx context.Context, accountID int64) (*Account, error) {
	xmClaudeSeedEnsureMu.Lock()
	defer xmClaudeSeedEnsureMu.Unlock()

	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil || !account.IsAnthropicOAuthOrSetupToken() {
		return nil, infraerrors.BadRequest("CLAUDE_OAUTH_REQUIRED", "only Claude OAuth / setup-token accounts have a seed API key")
	}
	if account.Extra == nil {
		account.Extra = map[string]any{}
	}
	// 0. 账号自己的 device_id（与种子电脑无关，每个账号一个，之后不变）
	if XMClaudeAccountClientID(account) == "" {
		clientID := generateClientID()
		if err := s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{XMClaudeClientIDExtraKey: clientID}); err != nil {
			return nil, fmt.Errorf("record account client id: %w", err)
		}
		account.Extra[XMClaudeClientIDExtraKey] = clientID
	}

	var key *APIKey
	if keyID := XMClaudeSeedAPIKeyID(account); keyID > 0 {
		if k, err := s.apiKeyRepo.GetByID(ctx, keyID); err == nil && k != nil {
			key = k
		}
	}
	var group *Group
	if groupID := XMClaudeSeedGroupID(account); groupID > 0 {
		if g, err := s.groupRepo.GetByID(ctx, groupID); err == nil && g != nil {
			group = g
		}
	}
	if key != nil && group != nil && key.GroupID != nil && *key.GroupID == group.ID &&
		xmContainsInt64(xmAccountGroupIDs(account), group.ID) {
		return account, nil
	}

	ownerID := int64(0)
	if key != nil {
		ownerID = key.UserID
	} else {
		admin, err := s.userRepo.GetFirstAdmin(ctx)
		if err != nil || admin == nil {
			return nil, fmt.Errorf("find admin user for seed key: %w", err)
		}
		ownerID = admin.ID
	}

	// 1. 种子分组
	if group == nil {
		input := &CreateGroupInput{
			Name:             fmt.Sprintf("xm-seed-%d", account.ID),
			Description:      fmt.Sprintf("账号 #%d（%s）的 Claude 指纹种子分组，自动创建，请勿删除或改绑", account.ID, account.Name),
			Platform:         PlatformAnthropic,
			RateMultiplier:   1,
			IsExclusive:      true,
			SubscriptionType: SubscriptionTypeStandard,
		}
		group, err = s.CreateGroup(ctx, input)
		if err != nil {
			// 同名分组残留（上次创建到一半）时换个名字再建
			input.Name = fmt.Sprintf("xm-seed-%d-%s", account.ID, xmRandomHex(3))
			if group, err = s.CreateGroup(ctx, input); err != nil {
				return nil, fmt.Errorf("create seed group: %w", err)
			}
		}
		if err := s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{XMClaudeSeedGroupExtraKey: group.ID}); err != nil {
			return nil, fmt.Errorf("record seed group: %w", err)
		}
		account.Extra[XMClaudeSeedGroupExtraKey] = group.ID
	}

	// 2. 账号绑定到种子分组（保留原有分组）
	if groupIDs := xmAccountGroupIDs(account); !xmContainsInt64(groupIDs, group.ID) {
		if err := s.accountRepo.BindGroups(ctx, account.ID, append(groupIDs, group.ID)); err != nil {
			return nil, fmt.Errorf("bind seed group: %w", err)
		}
	}

	// 3. 专属分组：key 的主人需要在允许列表里，否则请求时会被 GROUP_NOT_ALLOWED 拦下
	if err := s.userRepo.AddGroupToAllowedGroups(ctx, ownerID, group.ID); err != nil {
		return nil, fmt.Errorf("allow seed group for admin: %w", err)
	}

	groupID := group.ID
	if key != nil {
		// 4a. key 还在，只是分组变了：改绑同一个 key，不换 key
		if key.GroupID == nil || *key.GroupID != groupID {
			key.GroupID = &groupID
			if err := s.apiKeyRepo.Update(ctx, key, APIKeyUpdateFields{GroupID: true}); err != nil {
				return nil, fmt.Errorf("rebind seed api key: %w", err)
			}
		}
		if s.authCacheInvalidator != nil {
			s.authCacheInvalidator.InvalidateAuthCacheByKey(ctx, key.Key)
		}
		slog.Info("xm_claude_seed_key_repaired", "account_id", account.ID, "group_id", groupID, "api_key_id", key.ID)
		return account, nil
	}

	// 4b. 新建种子 key
	prefix := "sk-"
	if s.cfg != nil && s.cfg.Default.APIKeyPrefix != "" {
		prefix = s.cfg.Default.APIKeyPrefix
	}
	apiKey := &APIKey{
		UserID:  ownerID,
		Key:     prefix + xmRandomHex(32),
		Name:    xmTruncateRunes(fmt.Sprintf("xm-seed-%d %s", account.ID, account.Name), 100),
		GroupID: &groupID,
		Status:  StatusActive,
	}
	if err := s.apiKeyRepo.Create(ctx, apiKey); err != nil {
		return nil, fmt.Errorf("create seed api key: %w", err)
	}
	if err := s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{XMClaudeSeedAPIKeyExtraKey: apiKey.ID}); err != nil {
		return nil, fmt.Errorf("record seed api key: %w", err)
	}
	account.Extra[XMClaudeSeedAPIKeyExtraKey] = apiKey.ID
	slog.Info("xm_claude_seed_key_created", "account_id", account.ID, "group_id", groupID, "api_key_id", apiKey.ID)
	return account, nil
}

// XMGetClaudeFingerprintStatus 面板数据；顺带补建缺失的种子 key。
func (s *adminServiceImpl) XMGetClaudeFingerprintStatus(ctx context.Context, accountID int64) (*XMClaudeFingerprintStatus, error) {
	account, err := s.xmEnsureClaudeSeedKey(ctx, accountID)
	if err != nil {
		return nil, err
	}
	status := &XMClaudeFingerprintStatus{
		AccountID:    account.ID,
		GateEnabled:  xmClaudeFingerprintGateEnabled(s.cfg),
		MaxPatchLag:  xmClaudeMaxPatchLag,
		ClientID:     XMClaudeAccountClientID(account),
		SeedAPIKeyID: XMClaudeSeedAPIKeyID(account),
		SeedGroupID:  XMClaudeSeedGroupID(account),
	}
	if fp, ok := XMClaudeFingerprintFromAccount(account); ok {
		status.Ready = true
		status.Fingerprint = fp
		status.MinAllowedVersion = xmClaudeMinAllowedVersion(fp.Version)
		if pending, ok := XMClaudePendingFingerprintFromAccount(account); ok && CompareVersions(pending.Version, fp.Version) > 0 {
			status.Pending = pending
			status.PendingMinAllowedVersion = xmClaudeMinAllowedVersion(pending.Version)
		}
	}
	if status.SeedAPIKeyID > 0 {
		if key, err := s.apiKeyRepo.GetByID(ctx, status.SeedAPIKeyID); err == nil && key != nil {
			status.SeedAPIKey = key.Key
			status.SeedAPIKeyName = key.Name
		}
	}
	if status.SeedGroupID > 0 {
		if g, err := s.groupRepo.GetByID(ctx, status.SeedGroupID); err == nil && g != nil {
			status.SeedGroupName = g.Name
		}
	}
	return status, nil
}

// XMResetClaudeFingerprint 清空快照，账号回到"未就绪"，等种子 key 重新采集。
func (s *adminServiceImpl) XMResetClaudeFingerprint(ctx context.Context, accountID int64) (*XMClaudeFingerprintStatus, error) {
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil || !account.IsAnthropicOAuthOrSetupToken() {
		return nil, infraerrors.BadRequest("CLAUDE_OAUTH_REQUIRED", "only Claude OAuth / setup-token accounts have a fingerprint")
	}
	if err := s.accountRepo.UpdateExtra(ctx, accountID, map[string]any{
		XMClaudeFingerprintExtraKey:        nil,
		XMClaudeFingerprintPendingExtraKey: nil,
	}); err != nil {
		return nil, err
	}
	slog.Info("xm_claude_fingerprint_reset", "account_id", accountID)
	return s.XMGetClaudeFingerprintStatus(ctx, accountID)
}

// XMUpgradeClaudeFingerprint 把种子 key 客户端的新版本候选快照升为当前快照（手动升级）。
// 升级后，比新快照落后超过 xmClaudeMaxPatchLag 个补丁版本的 Claude Code 客户端会被拒绝。
func (s *adminServiceImpl) XMUpgradeClaudeFingerprint(ctx context.Context, accountID int64) (*XMClaudeFingerprintStatus, error) {
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil || !account.IsAnthropicOAuthOrSetupToken() {
		return nil, infraerrors.BadRequest("CLAUDE_OAUTH_REQUIRED", "only Claude OAuth / setup-token accounts have a fingerprint")
	}
	updates, promoted, err := xmPromotePendingClaudeFingerprint(account)
	if err != nil {
		return nil, err
	}
	if err := s.accountRepo.UpdateExtra(ctx, accountID, updates); err != nil {
		return nil, err
	}
	slog.Info("xm_claude_fingerprint_upgraded", "account_id", accountID, "version", promoted.Version)
	return s.XMGetClaudeFingerprintStatus(ctx, accountID)
}

func xmRandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return generateClientID()[:nBytes*2]
	}
	return hex.EncodeToString(b)
}

func xmTruncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}
