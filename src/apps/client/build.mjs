// Build the fused Waystation client into a self-contained static directory.
//
// There is no Vite step and no Node runtime in the product: the vendored DSH
// web shell is the renderer, `aw.services` is the only code we compile, and
// `window.__DSH_BOOT__` tells the shell which entries to load. The output can
// be served by any static file server or by the Go Server's WebDir.
//
// DSH 0.3 moved React, slots, primitives and dockkit out of the shell into
// client graph rows and introduced package-local chunks (`client.*.js`). Each
// package is therefore served from its own directory under `plugins/<id>/`;
// chunks resolve as siblings via the vendored dsh-client-modules patch.
//
// Build gates:
// - The vendored DSH tree is checked against vendor/dsh/INTEGRITY.json before
//   anything is emitted; a tampered, missing, or unrecorded vendored file fails
//   the build (see scripts/check-vendor-integrity.mjs).
// - Production builds exit non-zero when the first-screen gzip total exceeds
//   FIRST_SCREEN_BUDGET_BYTES. Pass --allow-budget-overrun to accept an
//   intentional overrun; --dev builds warn but do not fail.
import { createHash } from 'node:crypto'
import { cpSync, existsSync, mkdirSync, readFileSync, readdirSync, realpathSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { gzipSync } from 'node:zlib'
import { build } from 'esbuild'
import { verifyVendorIntegrity } from '../../../scripts/check-vendor-integrity.mjs'
import { withWaystationRunningMark } from './running-indicator.mjs'

const root = import.meta.dirname
const vendor = join(root, 'vendor/dsh')
const shellDir = join(vendor, 'web-shell')
const packagesDir = join(vendor, 'packages')

// First-screen gzip budget (index.html + shell bundle + eager plugin files).
// DSH 0.3 moved React 19, slots, primitives and dockkit out of the shell and
// into client graph rows, so the 0.2.2 budget of 1.8 MB is raised to 2.0 MB;
// lazy package chunks (shiki grammars) and shell fonts stay outside the count.
export const FIRST_SCREEN_BUDGET_BYTES = 2_000_000

const args = process.argv.slice(2)
if (args.includes('--help') || args.includes('-h')) {
  console.log([
    'Usage: node src/apps/client/build.mjs [--out <dir>] [--dev] [--clean] [--allow-budget-overrun]',
    '',
    'Builds the fused Waystation web client into src/apps/client/dist (or <dir>).',
    'The vendored DSH tree is verified against vendor/dsh/INTEGRITY.json first.',
    '  --out <dir>               output directory (default: dist; dist-dev with --dev)',
    '  --dev                     development boot flags; budget overruns warn but do not fail',
    '  --clean                   remove the output directory and exit',
    '  --allow-budget-overrun    let a production build exceed the first-screen gzip budget',
    `                            (${FIRST_SCREEN_BUDGET_BYTES} bytes) after printing a warning`,
  ].join('\n'))
  process.exit(0)
}
const dev = args.includes('--dev')
const cleanOnly = args.includes('--clean')
const allowBudgetOverrun = args.includes('--allow-budget-overrun')
const outArg = valueOf('--out')
const out = resolve(root, outArg ?? (dev ? 'dist-dev' : 'dist'))
/** Output-relative plugin files fetched on the first screen (entry + eager chunks). */
const eagerPluginFiles = new Set()

/**
 * Pure first-screen budget gate. Production builds fail on an overrun unless
 * `--allow-budget-overrun` was passed; `--dev` builds warn but never fail.
 */
export function evaluateFirstScreenBudget({
  firstScreenGzip,
  budget = FIRST_SCREEN_BUDGET_BYTES,
  mode = 'production',
  allowOverrun = false,
}) {
  if (typeof firstScreenGzip !== 'number' || !Number.isFinite(firstScreenGzip) || firstScreenGzip < 0) {
    throw new TypeError(`firstScreenGzip must be a non-negative finite number, got ${String(firstScreenGzip)}`)
  }
  if (typeof budget !== 'number' || !Number.isFinite(budget) || budget <= 0) {
    throw new TypeError(`budget must be a positive finite number, got ${String(budget)}`)
  }
  const overBudget = firstScreenGzip > budget
  const overBy = Math.max(0, firstScreenGzip - budget)
  const enforced = mode !== 'dev'
  const failed = overBudget && enforced && !allowOverrun
  let message = ''
  if (overBudget) {
    message =
      `first-screen gzip ${firstScreenGzip} bytes exceeds the ${budget} byte budget ` +
      `by ${overBy} bytes (${((overBy / budget) * 100).toFixed(1)}%)`
    if (!enforced) message += '; --dev builds report the overrun but do not enforce the budget'
    else if (allowOverrun) message += '; continuing because --allow-budget-overrun was passed'
    else message += '; rebuild with --allow-budget-overrun to accept the overrun, or reduce first-screen code'
  }
  return {
    ok: !failed,
    overBudget,
    failed,
    enforced,
    overrunAllowed: overBudget && enforced && allowOverrun,
    firstScreenGzip,
    budget,
    overBy,
    mode,
    message,
  }
}

const AW_SHIM_ID = '@deepseek-ai/dsh-api-gateway'

// The stock graph rows loaded by the fused client. Ordered by module-system
// dependency first: modules, the platform providers, renderer/frame, session
// surface, then conversation. `aw.services` and the gateway shim are appended
// after the packages they satisfy.
const GRAPH_ORDER = [
  'dsh-client-modules',
  'dsh-client-ui-react',
  'dsh-client-ui-slots',
  'dsh-client-ui-primitives',
  'dsh-client-ui-dockkit',
  'dsh-client-ui-renderer',
  'dsh-client-ui-theme',
  'dsh-client-locale',
  'dsh-client-shortcuts',
  'dsh-client-resources',
  'dsh-client-ui-layout',
  'dsh-client-ui-context-menu',
  'dsh-client-ui-session',
  'dsh-client-ui-session-status',
  'dsh-client-ui-responsive',
  'dsh-client-ui-workspace',
  'dsh-client-ui-sidebar',
  'dsh-client-file-upload',
  'dsh-client-ui-tool',
  'dsh-client-ui-file-drag',
  'dsh-client-ui-trajectory',
  'dsh-client-ui-settings',
  'dsh-client-ui-input-trigger',
  'dsh-client-ui-sidebar-right',
  'dsh-client-ui-conversation',
  'dsh-client-ui-chat',
  'dsh-client-ui-approval',
  'dsh-client-ui-attachment',
]

const GRAPH_PACKAGES = GRAPH_ORDER.map((short) => `@deepseek-ai/${short}`)
// Filled by main() from VERSIONS.json after the vendor integrity check.
let PLATFORM_MODULES = []

// Host-synced volatile configuration consumed by the 0.3 client plugins.
// Values match the upstream dsh-web-app defaults; a missing value leaves the
// SyncedConfig reference undefined, which disables or mis-sizes the feature.
const PACKAGE_CONFIG = {
  '@deepseek-ai/dsh-client-shortcuts': { stopSequenceMs: 500 },
  '@deepseek-ai/dsh-client-ui-context-menu': { resolutionTimeoutMs: 1000 },
  '@deepseek-ai/dsh-client-ui-workspace': { recentViewLimit: 10 },
  '@deepseek-ai/dsh-client-ui-conversation': { maxConcurrentFileUploads: 2 },
}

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

function sha256(input) {
  return createHash('sha256').update(input).digest('hex')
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

function copyShell() {
  const target = join(out, 'shell')
  mkdirSync(target, { recursive: true })
  // Copy the whole built shell tree, including fonts referenced relatively by
  // the shell CSS (`./fonts/*.woff2`). Missing fonts make the boot screen lose
  // its wordmark; the app itself injects its package CSS through module meta.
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

async function bundleModule(id, entryPoint, extraBanner = '') {
  const banner =
    extraBanner +
    `window.__ModuleLoader__.load({id:${JSON.stringify(id)},factory:(require)=>{var module={exports:{}};var exports=module.exports;`
  const footer = 'return module.exports;}});'
  const result = await build({
    entryPoints: [entryPoint],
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
    throw new Error(`esbuild produced ${result.outputFiles.length} outputs for ${id}; expected exactly one`)
  }
  const code = result.outputFiles[0].text
  if (!code.includes(`id:${JSON.stringify(id)}`)) throw new Error(`${id} bundle lost its loader banner`)
  const target = join(out, 'plugins', id)
  mkdirSync(target, { recursive: true })
  writeFileSync(join(target, 'client.js'), code)
  return { id, code, rev: `${id}-${sha256(code).slice(0, 12)}` }
}

function copyPackage(name) {
  const short = name.split('/').pop()
  const packageDir = join(packagesDir, short)
  const manifest = readJson(join(packageDir, 'package.json'))
  if (manifest.name !== name) throw new Error(`${short} package.json name is ${manifest.name}, expected ${name}`)
  const clientEntry = join(packageDir, 'lib/client.js')
  if (!existsSync(clientEntry)) throw new Error(`${name} has no lib/client.js`)
  const target = join(out, 'plugins', name)
  mkdirSync(target, { recursive: true })
  const source = readFileSync(clientEntry, 'utf8')
  const code = name === '@deepseek-ai/dsh-client-ui-chat' ? withWaystationRunningMark(source) : source
  writeFileSync(join(target, 'client.js'), code)
  // Package-local chunks: dsh-client-ui-react provides React/Virtual through
  // five siblings, dsh-client-ui-primitives carries the shiki grammar chunks.
  for (const file of readdirSync(join(packageDir, 'lib'))) {
    if (/^client\..+\.js$/.test(file) && !file.endsWith('.map')) {
      cpSync(join(packageDir, 'lib', file), join(target, file))
    }
  }
  // The entry registration's `deps` list (recursively) names the chunks the
  // module system fetches before the package can apply. Other package-local
  // chunks (for example the shiki grammar files) are lazy: count them in the
  // report, but not against the first-screen budget.
  eagerPluginFiles.add(`plugins/${name}/client.js`)
  for (const chunk of eagerChunkFiles(join(packageDir, 'lib'))) {
    eagerPluginFiles.add(`plugins/${name}/${chunk}`)
  }
  const assets = join(packageDir, 'lib/assets')
  if (existsSync(assets)) cpSync(assets, join(target, 'assets'), { recursive: true })
  const rev = `${manifest.version}+aw-w3-${sha256(code).slice(0, 8)}`
  const dshClient = manifest.dsh?.client ?? {}
  const inject = Array.isArray(dshClient.inject) ? dshClient.inject : []
  const external = Array.isArray(dshClient.external) ? dshClient.external : []
  const config = PACKAGE_CONFIG[name]
  return {
    id: name,
    rev,
    url: `plugins/${name}/client.js?rev=${encodeURIComponent(rev)}`,
    inject,
    external,
    immediately: dshClient.immediately === true,
    ...(config === undefined ? {} : { config }),
  }
}

/** Literal `deps` chunk references declared by every registration in a bundle. */
function chunkFilesReferencedBy(source) {
  const files = []
  let index = 0
  while ((index = source.indexOf('__ModuleLoader__.load({', index)) !== -1) {
    const factory = source.indexOf('factory:', index)
    const next = source.indexOf('__ModuleLoader__.load({', index + 1)
    if (factory === -1 || (next !== -1 && factory > next)) {
      index += 1
      continue
    }
    const header = source.slice(index, factory)
    const deps = header.match(/deps:(\[[^\]]*\])/)
    if (deps !== null) {
      for (const match of deps[1].matchAll(/`\.\/([^`]+)`|"\.\/([^"]+)"/g)) {
        files.push(match[1] ?? match[2])
      }
    }
    index = factory
  }
  return files
}

/** Chunk files (relative to the package lib dir) required eagerly by client.js. */
function eagerChunkFiles(libDir) {
  const eager = new Set()
  const queue = chunkFilesReferencedBy(readFileSync(join(libDir, 'client.js'), 'utf8'))
  while (queue.length > 0) {
    const file = queue.shift()
    if (!/^client\..+\.js$/.test(file) || eager.has(file)) continue
    const full = join(libDir, file)
    // Some chunks are registered inline in client.js (their names appear in
    // `deps` although no sibling file exists); only count separate files.
    if (!existsSync(full)) continue
    eager.add(file)
    queue.push(...chunkFilesReferencedBy(readFileSync(full, 'utf8')))
  }
  return eager
}

function makeGraphEntry(row) {
  return {
    id: row.id,
    url: row.url,
    rev: row.rev,
    inject: row.inject,
    external: row.external,
    immediately: row.immediately === true,
    ...(row.config === undefined ? {} : { config: row.config }),
  }
}

function makeBatch(row) {
  return {
    phase: row.id === '@deepseek-ai/dsh-client-modules' ? 'bootstrap' : 'application',
    url: row.url,
    rev: row.rev,
    entries: [row.id],
  }
}

function sizeReport() {
  const groups = {
    'index.html': { raw: 0, gzip: 0 },
    shell: { raw: 0, gzip: 0 },
    // Shell fonts are referenced by the shell CSS but only fetched when the
    // boot screen paints; keep them separate from the first-screen budget.
    'shell.assets': { raw: 0, gzip: 0 },
    plugins: { raw: 0, gzip: 0 },
    'plugins.lazy': { raw: 0, gzip: 0 },
    other: { raw: 0, gzip: 0 },
  }
  for (const file of walk(out)) {
    const relative = file.slice(out.length + 1).replaceAll('\\', '/')
    const lazyPluginChunk =
      /^plugins\/[^/]+\/[^/]+\/client\..+\.js$/.test(relative) && !eagerPluginFiles.has(relative)
    const group =
      relative === 'index.html'
        ? 'index.html'
        : relative.startsWith('shell/fonts/')
          ? 'shell.assets'
          : relative.startsWith('shell/')
            ? 'shell'
            : lazyPluginChunk
              ? 'plugins.lazy'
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

async function main() {
  if (cleanOnly) {
    rmSync(out, { recursive: true, force: true })
    console.log(`[build] removed ${out}`)
    return
  }

  if (!existsSync(shellDir) || !existsSync(packagesDir)) {
    console.error('[build] src/apps/client/vendor/dsh is missing; restore the vendored DSH web client (see docs/development.md)')
    process.exitCode = 1
    return
  }

  const integrity = verifyVendorIntegrity()
  if (!integrity.ok) {
    console.error('[build] vendored DSH integrity check failed; refusing to build:')
    for (const error of integrity.errors.slice(0, 20)) console.error(`[build]   ${error}`)
    if (integrity.errors.length > 20) console.error(`[build]   ... and ${integrity.errors.length - 20} more`)
    console.error(
      '[build] Any change under vendor/dsh/packages or vendor/dsh/web-shell must be delivered as a patch ' +
        'under vendor/dsh/patches and recorded in vendor/dsh/INTEGRITY.json (see vendor/dsh/README.md).',
    )
    process.exitCode = 1
    return
  }

  const versions = readJson(join(vendor, 'VERSIONS.json'))
  const DSH_VERSION = versions.release
  if (typeof DSH_VERSION !== 'string' || versions.stockGraph === undefined) {
    console.error('[build] vendor/dsh/VERSIONS.json is missing release/stockGraph; re-run scripts/vendor-dsh.mjs')
    process.exitCode = 1
    return
  }

  PLATFORM_MODULES = versions.stockGraph.platformModules
  if (!Array.isArray(PLATFORM_MODULES) || PLATFORM_MODULES.length === 0) {
    throw new Error('vendor/dsh/VERSIONS.json stockGraph.platformModules is missing')
  }
  const MIRRORED = new Set(versions.packages.map((row) => row.name))
  for (const name of GRAPH_PACKAGES) {
    if (!MIRRORED.has(name)) throw new Error(`vendor/dsh is missing graph package ${name}`)
  }
  for (const name of versions.packages.map((row) => row.name)) {
    if (!GRAPH_PACKAGES.includes(name)) throw new Error(`vendor/dsh contains package ${name} outside the stock graph`)
  }

  rmSync(out, { recursive: true, force: true })
  mkdirSync(join(out, 'plugins'), { recursive: true })

  const { shellEntry, shellCss } = copyShell()

  const graphRows = []
  const packageRows = new Map()
  for (const name of GRAPH_PACKAGES) {
    const row = copyPackage(name)
    packageRows.set(name, row)
    graphRows.push(row)
  }

  // AW's gateway shim answers the only external dependency of
  // dsh-client-ui-session-status (RemoteSnapshotStream) without mounting the
  // real api-gateway plugin, whose apply would provide a second `remote` service.
  const gatewayShim = await bundleModule(AW_SHIM_ID, join(root, 'src/aw-dsh-gateway-shim.client.ts'))
  graphRows.push({
    id: gatewayShim.id,
    rev: gatewayShim.rev,
    url: `plugins/${gatewayShim.id}/client.js?rev=${encodeURIComponent(gatewayShim.rev)}`,
    inject: [],
    external: [],
    immediately: false,
  })

  const plugin = await bundleModule('aw.services', join(root, 'src/aw-services.client.ts'))
  graphRows.push({
    id: 'aw.services',
    rev: plugin.rev,
    url: `plugins/aw.services/client.js?rev=${encodeURIComponent(plugin.rev)}`,
    inject: [],
    external: [],
    immediately: true,
  })

  const entries = graphRows.map(makeGraphEntry)
  const batches = graphRows.map(makeBatch)
  const graph = {
    rev: `aw-w3-${sha256(JSON.stringify({ entries, batches })).slice(0, 12)}`,
    release: { version: `${DSH_VERSION}+aw-w3`, commit: 'local' },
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
  const firstScreenGzip = sizes.groups['index.html'].gzip + sizes.groups.shell.gzip + sizes.groups.plugins.gzip
  const mode = dev ? 'dev' : 'production'
  const budget = evaluateFirstScreenBudget({
    firstScreenGzip,
    budget: FIRST_SCREEN_BUDGET_BYTES,
    mode,
    allowOverrun: allowBudgetOverrun,
  })
  const summary = {
    out,
    mode,
    shellEntry,
    entries: entries.length,
    pluginBytes: Buffer.byteLength(plugin.code),
    ...sizes,
    firstScreenGzip,
    budget: budget.budget,
    budgetOk: !budget.overBudget,
    budgetEnforced: budget.enforced,
    budgetOverrunAllowed: budget.overrunAllowed,
  }
  if (budget.overBudget) {
    console.error(`${budget.failed ? '[build] budget gate failed: ' : '[build] warning: '}${budget.message}`)
  }
  // The JSON size report is the final stdout output on success, including
  // --dev and --allow-budget-overrun; warnings and errors go to stderr.
  console.log(JSON.stringify(summary, null, 2))
  if (budget.failed) {
    console.error(
      '[build] production build aborted: first-screen gzip budget exceeded. ' +
        'Pass --allow-budget-overrun only if the increase is intentional.',
    )
    process.exitCode = 1
  }
}

function isEntryPoint() {
  if (process.argv[1] === undefined) return false
  try {
    return realpathSync(fileURLToPath(import.meta.url)) === realpathSync(resolve(process.argv[1]))
  } catch {
    return false
  }
}

if (isEntryPoint()) {
  main().catch((error) => {
    console.error(error instanceof Error ? (error.stack ?? error.message) : error)
    process.exitCode = 1
  })
}
