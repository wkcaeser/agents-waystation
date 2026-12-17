/**
 * Workspace grouping shared by the Waystation sidebar.
 *
 * Sessions from different harnesses (DSH, Codex, Claude Code, ACP) report
 * their working directory in that harness's own spelling. Windows harnesses
 * are the visible offender: Codex logs the extended-length form
 * (`\\?\C:\Users\...`), while DSH and Claude report the ordinary
 * `C:\Users\...` form. Grouping raw strings splits one physical workspace into
 * two rows, so canonicalize the path before using it as a key.
 */

export interface WorkspaceSessionRef {
  id: string
  cwd?: string | null
  host?: string | null
}

export interface WorkspaceGroup {
  /** Canonical directory path, used for display and new-session cwd. */
  path: string
  sessionIds: string[]
  hosts: string[]
  title: string
  displayTitle: string
}

const UNKNOWN_WORKSPACE = '(unknown)'

/**
 * Canonicalize one workspace directory without changing its meaning.
 *
 * - Strips Windows extended-length/device prefixes (`\\?\`, `\\.\`) and turns
 *   `\\?\UNC\server\share` back into `\\server\share`.
 * - Normalizes Windows separators, drive-letter case, and trailing separators.
 * - Collapses duplicate POSIX separators and trailing slashes.
 */
export function canonicalWorkspacePath(raw: string): string {
  let path = raw.trim()
  if (path === '') return UNKNOWN_WORKSPACE

  if (/^\\\\[?.]\\UNC\\/i.test(path)) {
    path = `\\\\${path.slice(8)}`
  } else if (/^\\\\[?.]\\/.test(path)) {
    path = path.slice(4)
  }

  if (/^[A-Za-z]:[\\/]/.test(path)) {
    path = path.replace(/\//g, '\\').replace(/\\{2,}/g, '\\')
    path = path.replace(/\\+$/, '')
    if (path.length === 2) path += '\\'
    return path[0].toUpperCase() + path.slice(1)
  }

  if (/^\\\\[^\\]+\\[^\\]+/.test(path)) {
    const rest = path.replace(/\//g, '\\').slice(2)
    return `\\\\${rest.replace(/\\{2,}/g, '\\').replace(/\\+$/, '')}`
  }

  path = path.replace(/\/+/g, '/')
  return path.length > 1 ? path.replace(/\/+$/, '') : path
}

/** Case-insensitive identity for Windows paths, exact identity for POSIX. */
export function workspacePathKey(raw: string): string {
  const canonical = canonicalWorkspacePath(raw)
  if (canonical === UNKNOWN_WORKSPACE) return canonical
  if (/^[A-Za-z]:\\/.test(canonical) || canonical.startsWith('\\\\')) {
    return canonical.toLowerCase()
  }
  return canonical
}

/** Sidebar title for a workspace path (its last path segment). */
export function workspaceBasename(path: string): string {
  const canonical = canonicalWorkspacePath(path)
  if (canonical === UNKNOWN_WORKSPACE) return UNKNOWN_WORKSPACE
  if (/^[A-Za-z]:\\$/.test(canonical)) return canonical
  const parts = canonical.split(/[\\/]/).filter(Boolean)
  return parts[parts.length - 1] ?? canonical
}

/**
 * Group sessions by their canonical working directory.
 *
 * Groups are sorted by path. Every workspace title carries its host name
 * (`projects · wk-2c2g-gg`) so rows remain unambiguous in the all-hosts view
 * even when only one machine reports a given directory. Equivalent paths from
 * different harnesses collapse into the same group; a group reached from more
 * than one host lists each host.
 */
export function buildWorkspaceGroups(sessions: Iterable<WorkspaceSessionRef>): WorkspaceGroup[] {
  const groups = new Map<string, WorkspaceGroup>()
  for (const session of sessions) {
    const path = canonicalWorkspacePath(session.cwd ?? '')
    const key = workspacePathKey(session.cwd ?? '')
    const group = groups.get(key) ?? {
      path,
      sessionIds: [],
      hosts: [],
      title: workspaceBasename(path),
      displayTitle: workspaceBasename(path),
    }
    group.sessionIds.push(session.id)
    const host = session.host?.trim() ?? ''
    if (host !== '' && !group.hosts.includes(host)) group.hosts.push(host)
    groups.set(key, group)
  }

  const ordered = [...groups.values()].sort((a, b) => a.path.localeCompare(b.path))
  for (const group of ordered) {
    const base = workspaceBasename(group.path)
    const hosts = [...group.hosts].sort((a, b) => a.localeCompare(b))
    const title = hosts.length > 0 ? `${base} · ${hosts.join(', ')}` : base
    group.title = title
    group.displayTitle = title
  }
  return ordered
}
