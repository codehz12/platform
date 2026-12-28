/**
 * Workspace-relative path helpers for the files Renderer
 * (design/capabilities/fs/paths.md).
 *
 * Paths are the only names the Renderer ever sends to the server. A name
 * entered by the user (new folder / rename / upload) must be a single segment:
 * no `/`, not `.`/`..` and no NUL. The helpers never resolve `..` locally; a
 * path that tries to escape is rejected before a request is made.
 */

/** Root is always represented by the empty string on the wire. */
export const ROOT_PATH = ''

/** True for a single directory-entry name. */
export function isValidSegment(name: string): boolean {
  if (name.length === 0) return false
  if (name === '.' || name === '..') return false
  if (name.includes('/')) return false
  if (name.includes('\0')) return false
  return true
}

/** Joins a directory path and a single (already validated) name. */
export function joinPath(dir: string, name: string): string {
  if (dir === '') return name
  if (name === '') return dir
  return `${dir}/${name}`
}

/** Splits a path into non-empty segments. Root yields an empty list. */
export function splitPath(path: string): string[] {
  if (path === '') return []
  return path.split('/').filter((segment) => segment.length > 0)
}

/** Parent directory, or `null` when `path` is already the root. */
export function parentPath(path: string): string | null {
  const segments = splitPath(path)
  if (segments.length === 0) return null
  segments.pop()
  return segments.join('/')
}

/** Last path segment (the download name), or `''` for the root. */
export function baseName(path: string): string {
  const segments = splitPath(path)
  return segments.length === 0 ? '' : segments[segments.length - 1]
}

/**
 * Canonical View-local path: root is `''`, leading/trailing `/` and repeated
 * separators are dropped. A lone `.` is treated as the root. `..` is kept so
 * validation can reject it instead of silently resolving it.
 */
export function canonicalViewPath(path: string): string {
  if (path === '' || path === '.') return ROOT_PATH
  const segments = path.split('/').filter((segment) => segment.length > 0)
  if (segments.length === 1 && segments[0] === '.') return ROOT_PATH
  return segments.join('/')
}

/**
 * Safe relative path check for values coming from the server (list result
 * `path`) or from a navigation request. Rejects absolute paths, empty
 * segments, `.`/`..` segments and NUL bytes.
 */
export function isSafeRelativePath(path: string): boolean {
  if (path === '') return true
  if (path.includes('\0')) return false
  if (path.startsWith('/')) return false
  return path
    .split('/')
    .every((segment) => segment.length > 0 && segment !== '.' && segment !== '..')
}
