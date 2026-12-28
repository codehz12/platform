export { FocusModel } from './focus'
export {
  collectViewIds,
  removeLayoutView,
  splitLayoutNode,
} from './split'
export type {
  LayoutNodeMutation,
  LayoutNodeRemoval,
  SplitDirection,
} from './split'
export { TabStrip, summarizeTabs } from './tabs'
export type { TabStripHandlers, TabSummary } from './tabs'
export { StatusBar, connectionStatusText } from './status-bar'
export { ShellUi } from './shell-ui'
export type {
  ShellUiHandlers,
  ShellUiPort,
  ShellViewStatus,
  TerminalInstanceEntry,
  TerminalInstancesState,
  WorkspaceOption,
  WorkspacesState,
  ExtensionOption,
  ExtensionsState,
  WebappOption,
  WebappsState,
} from './shell-ui'
