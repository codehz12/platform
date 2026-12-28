/**
 * Server workspace ids are opaque, stable and constrained by
 * design/server/workspaces.md: `ws-` + 1..63 lowercase letters/digits/hyphens.
 * Clients validate ids before persisting them or accepting them in results;
 * they never derive ids from host paths.
 */
export const WORKSPACE_ID_PATTERN = /^ws-[a-z0-9][a-z0-9-]{0,62}$/

export function isWorkspaceId(value: unknown): value is string {
  return typeof value === 'string' && WORKSPACE_ID_PATTERN.test(value)
}
