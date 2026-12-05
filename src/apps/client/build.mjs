// Build the fused Waystation client into a self-contained static directory.
//
// There is no Vite step and no Node runtime in the product: the vendored DSH
// web shell is the renderer, `aw.services` is the only code we compile, and
// `window.__DSH_BOOT__` tells the shell which entries to load. The output can
// be served by any static file server or by the Go Server's WebDir.
import { createHash } from 'node:crypto'
import { cpSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { basename, join, resolve } from 'node:path'
import { gzipSync } from 'node:zlib'
import { build } from 'esbuild'

const root = import.meta.dirname
const vendor = join(root, 'vendor/dsh')
const shellDir = join(vendor, 'web-shell')
const packagesDir = join(vendor, 'packages')

const args = process.argv.slice(2)
const dev = args.includes('--dev')
const cleanOnly = args.includes('--clean')
const outArg = valueOf('--out')
const out = resolve(root, outArg ?? (dev ? 'dist-dev' : 'dist'))

if (cleanOnly) {
  rmSync(out, { recursive: true, force: true })
  console.log(`[build] removed ${out}`)
  process.exit(0)
}

if (!existsSync(shellDir) || !existsSync(packagesDir)) {
  console.error('[build] src/apps/client/vendor/dsh is missing; restore the vendored DSH web client (see docs/development.md)')
  process.exit(1)
}

/**
 * Always-loaded graph: the shell, sidebar, workspace and session selection.
 * ui-conversation/ui-chat/ui-approval are loaded by the stock UI graph below.
 */
const CORE_ENTRIES = [
  { short: 'dsh-client-ui-renderer', immediately: true },
  { short: 'dsh-client-ui-theme', immediately: true },
  { short: 'dsh-client-locale', immediately: true },
  { short: 'dsh-client-shortcuts' },
  { short: 'dsh-client-resources' },
  { short: 'dsh-client-ui-layout' },
  { short: 'dsh-client-ui-context-menu' },
  { short: 'dsh-client-ui-session' },
  { short: 'dsh-client-ui-workspace' },
  { short: 'dsh-client-ui-sidebar' },
]

// Full stock conversation surface. It is always part of the graph now that
// the AW conversation fallback is deleted; it reuses DSH's own
// ui-conversation/ui-chat renderers and the packages they inject, while the AW
// layer only supplies sessions/remote/fileUpload. The legacy `--stock-ui` flag
// is accepted for old scripts and changes nothing.
const STOCK_UI_ENTRIES = [
  { short: 'dsh-client-file-upload' },
  { short: 'dsh-client-ui-tool' },
  { short: 'dsh-client-ui-file-drag' },
  { short: 'dsh-client-ui-trajectory' },
  { short: 'dsh-client-ui-settings' },
  { short: 'dsh-client-ui-input-trigger' },
  { short: 'dsh-client-ui-sidebar-right' },
  { short: 'dsh-client-ui-conversation' },
  { short: 'dsh-client-ui-chat' },
  { short: 'dsh-client-ui-approval' },
  { short: 'dsh-client-ui-attachment' },
]
const STOCK_CHAT_ENTRIES = [
  { short: 'dsh-client-ui-chat' },
  { short: 'dsh-client-ui-tool' },
  { short: 'dsh-client-ui-approval' },
  { short: 'dsh-client-ui-attachment' },
  { short: 'dsh-client-ui-input-trigger' },
]
const STOCK_CONVERSATION_ENTRIES = [
  { short: 'dsh-client-ui-conversation' },
  { short: 'dsh-client-file-upload' },
  { short: 'dsh-client-ui-file-drag' },
]
const STOCK_AUX_ENTRIES = [
  { short: 'dsh-client-ui-trajectory' },
  { short: 'dsh-client-ui-settings' },
  { short: 'dsh-client-ui-sidebar-right' },
]


const PLATFORM_MODULES = [
  'react',
  'react/jsx-runtime',
  'react-dom',
  'react-dom/client',
  '@deepseek-ai/cordis',
  'zod',
  '@tanstack/react-virtual',
  '@deepseek-ai/dsh-client-store',
  '@deepseek-ai/dsh-client-ui-slots',
  '@deepseek-ai/dsh-client-ui-primitives',
  '@deepseek-ai/dsh-client-ui-dockkit',
]

function valueOf(flag) {
  const index = args.indexOf(flag)
  if (index === -1) return undefined
  const value = args[index + 1]
  if (value === undefined || value.startsWith('--')) {
    console.error(`[build] ${flag} needs a value`)
    process.exit(1)
  }
  return value
}

function readJson(path) {
  return JSON.parse(readFileSync(path, 'utf8'))
}

function sha256(text) {
  return createHash('sha256').update(text).digest('hex')
}


function copyShell() {
  const target = join(out, 'shell')
  mkdirSync(target, { recursive: true })
  // Copy nested asset directories too: the shell lazily imports
  // `./langs/<name>-<hash>.js` for syntax highlighting and its CSS references
  // `./fonts/*.woff2` for math rendering. Dropping them made the lazy import hit
  // the SPA fallback (HTML with a 200), which surfaced as an unhandled
  // "Failed to fetch dynamically imported module" and a fatal error panel.
  for (const name of readdirSync(shellDir)) {
    const source = join(shellDir, name)
    if (statSync(source).isDirectory()) cpSync(source, join(target, name), { recursive: true })
    else cpSync(source, join(target, name))
  }
  const shellEntry = readdirSync(shellDir).find((name) => /^index-.*\.js$/.test(name))
  const shellCss = readdirSync(shellDir).filter((name) => name.endsWith('.css'))
  if (shellEntry === undefined) throw new Error('vendor/dsh/web-shell has no index-*.js entry')
  if (shellCss.length === 0) throw new Error('vendor/dsh/web-shell has no CSS')
  return { shellEntry, shellCss }
}

async function buildPlugin() {
  const banner =
    "window.__ModuleLoader__.load({id:'aw.services',factory:(require)=>{var module={exports:{}};var exports=module.exports;"
  const footer = 'return module.exports;}});'
  const result = await build({
    entryPoints: [join(root, 'src/aw-services.client.ts')],
    bundle: true,
    write: false,
    format: 'cjs',
    platform: 'neutral',
    target: 'es2022',
    external: PLATFORM_MODULES,
    banner: { js: banner },
    footer: { js: footer },
    logLevel: 'warning',
  })
  if (result.outputFiles.length !== 1) {
    throw new Error(`esbuild produced ${result.outputFiles.length} outputs; expected exactly one`)
  }
  const code = result.outputFiles[0].text
  if (!code.includes("id:'aw.services'")) throw new Error('aw.services bundle lost its loader banner')
  const target = join(out, 'plugins/aw.services')
  mkdirSync(target, { recursive: true })
  writeFileSync(join(target, 'client.js'), code)
  return { code, rev: `aw.services-${sha256(code).slice(0, 12)}` }
}

// First-paint branding for the stock sidebar. The AW slot still owns the live
// brand, but the fallback is what a slow cold boot paints before slots mount.
// Patch only the vendored built artifact at build time; DSH upgrades must keep
// these fallback shapes in sync.
const VENDOR_AW_MARK = `(0, react_jsx_runtime.jsx)("span", {
  style: { width: "24px", height: "24px", borderRadius: "7px", background: "#9ecbff", color: "#0b0b0e", display: "inline-flex", alignItems: "center", justifyContent: "center", fontSize: "10px", fontWeight: "700" },
  "aria-label": "Agents Waystation",
  children: "AW"
})`

function patchVendorBranding(code, id) {
  if (id === '@deepseek-ai/dsh-client-ui-chat') {
    return code.replace(
      '(0, react_jsx_runtime.jsx)(RunningWhaleTail, {})',
      `(0, react_jsx_runtime.jsx)("span", {
        style: { width: "14px", height: "14px", borderRadius: "4px", background: "#9ecbff", color: "#0b0b0e", display: "inline-flex", alignItems: "center", justifyContent: "center", fontSize: "7px", fontWeight: "700" },
        "aria-hidden": "true",
        children: "AW"
      })`,
    )
  }
  if (id !== '@deepseek-ai/dsh-client-ui-sidebar') return code
  return code
    .replaceAll('(0, react_jsx_runtime.jsx)(_deepseek_ai_dsh_client_ui_primitives.FishLogo, { size: 24 })', VENDOR_AW_MARK)
    .replaceAll('t("brand.localBuild")', '"Agents Waystation"')
}

function copyCoreEntry(entry) {
  const packageDir = join(packagesDir, entry.short)
  const manifest = readJson(join(packageDir, 'package.json'))
  const clientEntry = join(packageDir, 'lib/client.js')
  if (!existsSync(clientEntry)) throw new Error(`${entry.short} has no lib/client.js`)
  const id = manifest.name
  const target = join(out, 'plugins', id)
  mkdirSync(target, { recursive: true })
  const code = patchVendorBranding(readFileSync(clientEntry, 'utf8'), id)
  const assets = join(packageDir, 'lib/assets')
  if (existsSync(assets)) cpSync(assets, join(target, 'assets'), { recursive: true })
  return { id, version: manifest.version, code, rev: `${manifest.version}+aw-w2-${sha256(code).slice(0, 8)}` }
}

function makeEntry(id, rev, immediately, batchUrl, batchEntries) {
  const url = `plugins/${id}/client.js?rev=${encodeURIComponent(rev)}`
  const batch = batchUrl === undefined
    ? { phase: 'application', url, rev, entries: [id] }
    : { phase: 'application', url: batchUrl, rev: `aw.bundle-${sha256(batchEntries.map((entry) => entry.code).join('\n;\n')).slice(0, 12)}`, entries: batchEntries.map((entry) => entry.id) }
  return {
    entry: { id, url: batchUrl ?? url, rev: batch.rev, inject: [], external: [], immediately: immediately === true },
    batch,
  }
}

function walk(dir) {
  const files = []
  for (const name of readdirSync(dir)) {
    const full = join(dir, name)
    if (statSync(full).isDirectory()) files.push(...walk(full))
    else files.push(full)
  }
  return files
}

function sizeReport() {
  const groups = {
    'index.html': { raw: 0, gzip: 0 },
    shell: { raw: 0, gzip: 0 },
    // Lazy shell assets (syntax-highlight grammars, KaTeX fonts) are fetched
    // only when a rendered message needs them; they must not count against the
    // first-screen budget.
    'shell.assets': { raw: 0, gzip: 0 },
    plugins: { raw: 0, gzip: 0 },
    other: { raw: 0, gzip: 0 },
  }
  for (const file of walk(out)) {
    const relative = file.slice(out.length + 1).replaceAll('\\', '/')
    const group =
      relative === 'index.html'
        ? 'index.html'
        : relative.startsWith('shell/langs/') || relative.startsWith('shell/fonts/')
          ? 'shell.assets'
          : relative.startsWith('shell/')
            ? 'shell'
            : relative.startsWith('plugins/')
              ? 'plugins'
              : 'other'
    const bytes = readFileSync(file)
    groups[group].raw += bytes.length
    groups[group].gzip += gzipSync(bytes).length
  }
  const total = { raw: 0, gzip: 0 }
  for (const value of Object.values(groups)) {
    total.raw += value.raw
    total.gzip += value.gzip
  }
  return { groups, total }
}

rmSync(out, { recursive: true, force: true })
mkdirSync(join(out, 'plugins'), { recursive: true })

const { shellEntry, shellCss } = copyShell()

// The bootstrap module must execute before the shell module; it is preloaded by
// the HTML gate and is not a graph entry.
const modulesDir = join(out, 'plugins/@deepseek-ai/dsh-client-modules')
mkdirSync(modulesDir, { recursive: true })
cpSync(join(packagesDir, 'dsh-client-modules/lib/client.js'), join(modulesDir, 'client.js'))
const modulesAssets = join(packagesDir, 'dsh-client-modules/lib/assets')
if (existsSync(modulesAssets)) cpSync(modulesAssets, join(modulesDir, 'assets'), { recursive: true })

const plugin = await buildPlugin()
const entries = []
const batches = []
entries.push(makeEntry('aw.services', plugin.rev, true).entry)
batches.push(makeEntry('aw.services', plugin.rev, true).batch)

// The v1 AW conversation fallback is deleted with the v1 message pipeline;
// the fused client is always the full stock DSH surface.
const groups = [
  { name: 'aw.core.bundle', entries: CORE_ENTRIES },
  { name: 'aw.chat.bundle', entries: STOCK_CHAT_ENTRIES },
  { name: 'aw.conversation.bundle', entries: STOCK_CONVERSATION_ENTRIES },
  { name: 'aw.aux.bundle', entries: STOCK_AUX_ENTRIES },
]
const allRows = new Map()
for (const group of groups) {
  for (const core of group.entries) allRows.set(core.short, { core, ...copyCoreEntry(core) })
}
for (const group of groups) {
  const rows = group.entries.map((core) => allRows.get(core.short))
  if (rows.length === 0) continue
  const bundleCode = rows.map((row) => row.code).join('\n;\n')
  const bundleTarget = join(out, 'plugins', group.name)
  mkdirSync(bundleTarget, { recursive: true })
  writeFileSync(join(bundleTarget, 'client.js'), bundleCode)
  const rev = `${group.name}-${sha256(bundleCode).slice(0, 12)}`
  const bundleUrl = `plugins/${group.name}/client.js?rev=${encodeURIComponent(rev)}`
  for (const row of rows) {
    const graphRow = makeEntry(row.id, row.rev, row.core.immediately, bundleUrl, rows)
    entries.push(graphRow.entry)
  }
  batches.push({ phase: 'application', url: bundleUrl, rev, entries: rows.map((row) => row.id) })
}

const graph = {
  rev: `aw-w2-${sha256(JSON.stringify({ entries, batches })).slice(0, 12)}`,
  release: { version: '0.2.2-rc.1+aw-w2', commit: 'local' },
  entries,
  batches,
}

const html = readFileSync(join(root, 'index.html'), 'utf8')
const bootJson = JSON.stringify(graph, null, 2)
const cssLinks = shellCss
  .map((name) => `<link rel="stylesheet" href="shell/${name}" />`)
  .join('\n    ')
const rendered = html
  .replace('/*__BOOT_JSON__*/{}', bootJson)
  .replace('/*__AW_CLIENT_DEV__*/false', dev ? 'true' : 'false')
  .replaceAll('__SHELL_ENTRY__', `shell/${shellEntry}`)
  .replace('<!--__SHELL_CSS__-->', cssLinks)
  .replace('</head>', '  <link rel="icon" type="image/png" href="icon.png" />\n</head>')

for (const needle of ['http://', 'https://']) {
  if (rendered.includes(needle)) throw new Error(`dist/index.html contains ${needle}`)
}
if (!rendered.includes('"url": "plugins/aw.services/client.js')) {
  throw new Error('boot graph does not carry relative plugin URLs')
}
writeFileSync(join(out, 'index.html'), rendered)
// Shell-only first-run screen: lets Android/desktop point at any self-hosted
// server (including http://127.0.0.1) before loading the server's web client.
cpSync(join(root, 'connect.html'), join(out, 'connect.html'))
// Desktop-only local preferences window (launch switches). It only talks to
// the Tauri commands, so it is never served by the Server.
cpSync(join(root, 'settings.html'), join(out, 'settings.html'))
// Frameless-shell title bar (desktop only) and the shared app icon used as the
// web favicon; the Android/desktop installers use the same source PNG.
cpSync(join(root, 'shell.html'), join(out, 'shell.html'))
cpSync(join(root, 'icon.png'), join(out, 'icon.png'))
// Native Google sign-in needs OAuth client identifiers at runtime. They are
// build-time configuration, never source constants: a fork supplies its own
// client IDs through the environment and the shells fall back to the browser
// flow when they are empty.
const clientConfig = {
  // Server the packaged shells point at on first run. Forks can override this
  // without editing HTML: WAYSTATION_DEFAULT_SERVER_URL=https://example.com.
  defaultServerUrl: process.env.WAYSTATION_DEFAULT_SERVER_URL ?? 'https://aw.wkcaeser.top',
  googleAndroidClientId: process.env.WAYSTATION_GOOGLE_ANDROID_CLIENT_ID ?? '',
  googleDesktopClientId: process.env.WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID ?? '',
  googleDesktopClientSecret: process.env.WAYSTATION_GOOGLE_DESKTOP_CLIENT_SECRET ?? '',
}
writeFileSync(join(out, 'client-config.js'), `window.__WAYSTATION_CLIENT_CONFIG__ = ${JSON.stringify(clientConfig)};\n`)
// Web Push service worker: the server sends {title, body, tag, url} payloads.
cpSync(join(root, 'sw.js'), join(out, 'sw.js'))

const sizes = sizeReport()
const summary = {
  out,
  mode: dev ? 'dev' : 'production',
  shellEntry,
  entries: entries.length,
  pluginBytes: Buffer.byteLength(plugin.code),
  ...sizes,
  firstScreenGzip: sizes.groups['index.html'].gzip + sizes.groups.shell.gzip + sizes.groups.plugins.gzip,
  // First-screen gzip budget (index + shell + plugins).
  budget: 1_800_000,
  budgetOk: sizes.groups['index.html'].gzip + sizes.groups.shell.gzip + sizes.groups.plugins.gzip <= 1_800_000,
}
console.log(JSON.stringify(summary, null, 2))
