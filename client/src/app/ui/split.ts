import type { LayoutNode } from '../../persistence'

export type SplitDirection = 'row' | 'column'

export interface LayoutNodeMutation {
  readonly node: LayoutNode
  readonly changed: boolean
}

export interface LayoutNodeRemoval {
  readonly node: LayoutNode | null
  readonly removed: boolean
}

/** Replaces the leaf for `targetViewId` with a split containing the new view. */
export function splitLayoutNode(
  node: LayoutNode,
  targetViewId: string,
  direction: SplitDirection,
  newViewId: string,
): LayoutNodeMutation {
  if (node.type === 'view') {
    if (node.viewId !== targetViewId) return { node, changed: false }
    return {
      node: {
        type: 'split',
        direction,
        children: [node, { type: 'view', viewId: newViewId }],
      },
      changed: true,
    }
  }

  let changed = false
  const children = node.children.map((child) => {
    if (changed) return child
    const result = splitLayoutNode(child, targetViewId, direction, newViewId)
    if (!result.changed) return child
    changed = true
    return result.node
  })
  return changed ? { node: { ...node, children }, changed: true } : { node, changed: false }
}

/** Removes the leaf for `viewId`, collapsing empty/single-child splits. */
export function removeLayoutView(node: LayoutNode, viewId: string): LayoutNodeRemoval {
  if (node.type === 'view') {
    return node.viewId === viewId
      ? { node: null, removed: true }
      : { node, removed: false }
  }

  let removed = false
  const children: LayoutNode[] = []
  for (const child of node.children) {
    const result = removeLayoutView(child, viewId)
    if (result.removed) removed = true
    if (result.node) children.push(result.node)
  }
  if (!removed) return { node, removed: false }
  if (children.length === 0) return { node: null, removed: true }
  if (children.length === 1) return { node: children[0] as LayoutNode, removed: true }
  return { node: { type: 'split', direction: node.direction, children }, removed: true }
}

/** Leaf view ids in tree order; used for tabs and removal lookups. */
export function collectViewIds(node: LayoutNode): string[] {
  if (node.type === 'view') return [node.viewId]
  return node.children.flatMap(collectViewIds)
}
