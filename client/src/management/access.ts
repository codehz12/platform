import type { ConnectionState } from '../transport/connection'

export type ManagementReason =
  | 'admin-remote-disabled'
  | 'operator'
  | 'not-ready'
  | 'owner-readonly'

export interface ManagementAccess {
  visible: boolean
  enabled: boolean
  canMutate: boolean
  canEditLocalOnly: boolean
  reason?: ManagementReason
  capability: string
  mode: 'managed' | 'owner'
  role?: string
}

export interface ManagementAccessInput {
  status: ConnectionState
  capabilities?: readonly string[]
  role?: string
  accessMode?: string
}

export const MANAGEMENT_CAPABILITY = 'platform.admin.v1'

/**
 * Computes the single management entry's access descriptor. Authorization is
 * still enforced by server AdminCall; this is only discoverability/UX gating.
 */
export function computeManagementAccess(input: ManagementAccessInput): ManagementAccess {
  const owner = input.accessMode === 'owner'
  const role = input.role
  if (input.status !== 'ready') {
    return {
      visible: false,
      enabled: false,
      canMutate: false,
      canEditLocalOnly: false,
      reason: 'not-ready',
      capability: MANAGEMENT_CAPABILITY,
      mode: owner ? 'owner' : 'managed',
      ...(role !== undefined ? { role } : {}),
    }
  }
  const hasCapability = input.capabilities?.includes(MANAGEMENT_CAPABILITY) === true
  if (owner) {
    return {
      visible: true,
      enabled: hasCapability,
      canMutate: hasCapability,
      canEditLocalOnly: hasCapability,
      ...(hasCapability ? {} : { reason: 'owner-readonly' as const }),
      capability: MANAGEMENT_CAPABILITY,
      mode: 'owner',
      ...(role !== undefined ? { role } : {}),
    }
  }
  if (hasCapability) {
    return {
      visible: true,
      enabled: true,
      canMutate: true,
      canEditLocalOnly: false,
      capability: MANAGEMENT_CAPABILITY,
      mode: 'managed',
      ...(role !== undefined ? { role } : {}),
    }
  }
  if (role === 'admin') {
    return {
      visible: true,
      enabled: false,
      canMutate: false,
      canEditLocalOnly: false,
      reason: 'admin-remote-disabled',
      capability: MANAGEMENT_CAPABILITY,
      mode: 'managed',
      ...(role !== undefined ? { role } : {}),
    }
  }
  return {
    visible: false,
    enabled: false,
    canMutate: false,
    canEditLocalOnly: false,
    reason: 'operator',
    capability: MANAGEMENT_CAPABILITY,
    mode: 'managed',
    ...(role !== undefined ? { role } : {}),
  }
}

export function managementReasonLabel(reason: ManagementReason | undefined): string {
  switch (reason) {
    case 'admin-remote-disabled':
      return '远程管理未开启：请在服务器设置 [admin] remote=true'
    case 'owner-readonly':
      return 'owner 模式当前连接没有管理 capability，管理页只读'
    case 'not-ready':
      return '连接尚未就绪'
    case 'operator':
      return '仅管理员设备可管理服务器'
    default:
      return '当前设备没有管理入口'
  }
}
