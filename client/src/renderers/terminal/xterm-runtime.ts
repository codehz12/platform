// `@xterm/addon-fit` is shipped as a UMD bundle that reads the browser global
// `self` at module-evaluation time. Renderers are also imported by Node-based
// unit tests (the browser surface is only constructed in the browser/jsdom),
// so define that browser alias before the addon module is evaluated. In a
// browser or worker `self` already exists and this is a no-op.
const globalScope = globalThis as unknown as { self?: unknown }
if (globalScope.self === undefined) {
  globalScope.self = globalThis
}
