import { apiClient } from '../client'

// Claude OAuth 账号指纹快照与种子 key（xm 补丁，后端见 service/xm_claude_fingerprint.go）

export interface XMClaudeFingerprint {
  client_id: string
  user_agent: string
  version: string
  entrypoint: string
  headers: Record<string, string>
  anthropic_beta?: string
  session_header: boolean
  seeded_at: number
  seeded_api_key_id: number
  seeded_ip?: string
}

export interface XMClaudeFingerprintStatus {
  account_id: number
  gate_enabled: boolean
  ready: boolean
  fingerprint?: XMClaudeFingerprint
  // 当前快照下允许的最低 Claude Code 版本（最多落后 max_patch_lag 个补丁版本）
  min_allowed_version?: string
  max_patch_lag: number
  // 种子 key 的客户端已经用上、但还没手动升级的新版本；pending_min_allowed_version 是升级后的最低可用版本
  pending?: XMClaudeFingerprint
  pending_min_allowed_version?: string
  // 账号自己的 device_id（不是种子电脑的），建种子 key 时生成，之后不变
  client_id: string
  seed_api_key_id: number
  seed_api_key?: string
  seed_api_key_name?: string
  seed_group_id: number
  seed_group_name?: string
}

// 获取指纹状态；种子 key 不存在时后端会自动创建。
export async function getXMClaudeFingerprint(id: number): Promise<XMClaudeFingerprintStatus> {
  const { data } = await apiClient.get<XMClaudeFingerprintStatus>(`/admin/accounts/${id}/xm-claude-fingerprint`)
  return data
}

// 把种子 key 客户端已经用上的新版本升为当前快照（手动升级，不会自动发生）。
export async function upgradeXMClaudeFingerprint(id: number): Promise<XMClaudeFingerprintStatus> {
  const { data } = await apiClient.post<XMClaudeFingerprintStatus>(`/admin/accounts/${id}/xm-claude-fingerprint/upgrade`)
  return data
}

// 清空快照，账号回到"未就绪"，等种子 key 重新采集。
export async function resetXMClaudeFingerprint(id: number): Promise<XMClaudeFingerprintStatus> {
  const { data } = await apiClient.post<XMClaudeFingerprintStatus>(`/admin/accounts/${id}/xm-claude-fingerprint/reset`)
  return data
}
